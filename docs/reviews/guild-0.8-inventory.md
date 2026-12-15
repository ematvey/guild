# Guild 0.8.0 contract inventory

Authoritative baseline inventory of every production entry point in the TypeScript reference server (`apps/server` at `pre-server-refactor`) and pre-experiment baseline (`2cd1be6f`), with its 0.8.0 disposition, decision ID, active callers, and target Go package layout.

## Decision index

| ID | Summary |
|---|---|
| **G01** | Published Apps execute live data functions through the supported Gateway tool path with viewer reach checks, write confirmations, remembered grants, and grant revocation. |
| **G02** | Chat-driven App authoring, discovery, inspection, update, and sharing tools run as Guild Actor MCP tools; published Apps push live via `app_list`. |
| **G03** | OpenUI fence grammar and component guidance inject automatically per Turn when Generated UI is enabled. |
| **G04** | Sign-in is SSO-only through Keycloak OIDC. Guild verifies required IdP credentials (refresh token + usable ID token) before issuing a Guild session; password login and local bootstrap are retired. |
| **G05** | Control Center configures the kagent Agent for new Threads; default mode has no Member Agent picker. Missing kagent Sessions record one durable `"Session was restored from transcript"` event, and Agents query full Thread history through `thread_history` and `thread_search` tools. |
| **G06** | Remote-image policy defaults to `auto`, preserving saved organization policy where configured. |
| **G07** | Members manage recurring Routines in Guild (`create`, `view`, `edit`, `pause`, `resume`, `run now`, `delete`). Guild stores schedules and claims due occurrences durably. One-time reminders and native kagent schedule migration are retired. |
| **G08** | Routines are Member-owned and deliver to a linked Guild Thread, decoupled from legacy Guild Agents. Control Center configures the kagent Routine execution Agent separately from the Thread Agent. |
| **G09** | Routine runs are unattended: approval-required actions auto-deny and return the denial to the runtime. Terminal failures post one notice in the delivery Thread; three consecutive failed scheduled runs auto-pause the Routine. |
| **G10** | Guild-managed background workers and coordinator are retired; historical database records survive migration for future cleanup. |
| **G11** | Steer is replaced by **Stop and send** (cancel active kagent Task, await terminal settlement, submit selected input once in the same Session). Manual compaction requires a recognized `guild.dev/compaction-command` Harness annotation and server revalidation. |
| **G12** | Queued messages remain visible across admission (FIFO order) and support **Remove** and **Stop and send**. |
| **G13** | Per-Turn system instructions assemble dynamically via the AgentTemplate placeholder, including automatic Skills discovery/injection, Skills publishing, and Project `AGENTS.md`. Legacy Agent workspace file browsing is retired. |
| **G14** | Hosted Threads automatically supply current attachments, keep earlier Thread files accessible, deliver Agent output files even on file-less turns, and support audio attachments. |
| **G15** | Paired-Machine Project tools expose `project_read`, `project_write`, `project_edit`, and `project_exec` mirroring local Agent workflows with exact-byte/binary transfer, Project scoping, static exec policy, and exact-call approvals. |
| **G16** | Context meter displays only when the active kagent Session reports occupancy (`occupied tokens` and `context_limit`) via the optional A2A extension, clearing on compaction or Session replacement. |
| **G17** | PostgreSQL is Guild's only database. ClickHouse is retired completely. Usage token aggregates, Activity conversation totals, and Skill `read_stats` are stored and queried in PostgreSQL; Agent Gateway owns spend and quota enforcement. |
| **G18** | Guild-owned LLM proxy (`/openai/v1/*`, `/anthropic/v1/*`), direct integration HTTP script API (`/api/v1/integrations*`), legacy Gateway admin, legacy org integrations/plugin catalogs, and the CLI `--model` flag are retired. Members manage personal MCP connections in Guild UI, exposed to Agents through one member-filtered Gateway MCP route. |
| **G19** | Control Center manages Guild product settings (workspace name/logo, Thread/Routine target Agents, managed kagent registry); kagent and Agent Gateway own runtime routing/providers/policies. Telemetry is always on; the admin telemetry toggle is retired. |
| **U01** | Keycloak owns all user identity, admin roles (`GUILD_OIDC_ADMIN_ROLE`, default `guild-admin` -> `admin`), and group membership (`GUILD_OIDC_GROUPS_CLAIM` -> synced Guild `teams` + `team_members`). |
| **U02** | Breaking HTTP and WebSocket wire changes are permitted for `0.8.0`; obsolete compatibility aliases and retired fields are removed directly. |

## Summary counts

| Surface | Total inventoried | Retained | Replaced | Retired |
|---|---:|---:|---:|---:|
| HTTP endpoints (reference + `2cd1be6f` + non-API; plus 1 surface mirroring hook) | 262 | 140 | 30 | 92 |
| WebSocket `ServerFrame` variants | 40 | 33 | 4 | 3 |
| WebSocket `ClientFrame` variants | 5 | 4 | 1 | 0 |
| WebSocket `StreamEvent` variants (inside `live_frame`) | 11 | 10 | 1 | 0 |
| PostgreSQL `LISTEN`/`NOTIFY` channels (incl. `guild_notify_barrier`) | 19 | 15 | 2 | 2 |
| Paired-Machine WebSocket ops (`machine_request` + `tool_dispatch`) | 12 | 9 | 3 | 0 |
| Background jobs, loops, and timers | 12 | 9 | 1 | 2 |
| Helm chart manifests (`Chart.yaml`, `values.yaml`, 5 templates) | 7 | 3 | 4 | 0 |
| Environment variables (`GUILD_*`, `OTEL_*`, `NODE_ENV`) | 64 | 54 | 5 | 5 |

---

## 1. HTTP routes

### 1.1 Surface contract mirroring (`platform/http/client-contract.ts`)

| Mechanism | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|
| `/api/v1/work/*` and `/api/v1/control/*` mirrored route prefixes + `x-guild-client-surface: guild` filter | **Retained** | Core | `apps/desktop/src/lib/session.ts` (`MODE === "control"` rewrites `/api/v1/` -> `/api/v1/control/`; Work sends `x-guild-client-surface: guild`) | Keep surface separation in Go router middleware; update Work/Control allowlists to match 0.8.0 retained/replaced routes (add `/api/v1/routines*` and `/api/v1/mcp*` to Work; remove retired admin/auth routes). |

### 1.2 Non-API, health, telemetry, and static SPA routes (`app.ts`, `faro.ts`, `web.ts`)

| Method & Path | Source | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|---|
| `GET /api/v1/health` | `app.ts` | **Retained** | Core | Helm readinessProbe, ops | Returns `{status, version, commit}`. |
| `POST /faro/collect` | `faro.ts` | **Retained** | G19 | `apps/desktop/src/lib/telemetry.ts` | Unauthenticated fire-and-forget proxy to `GUILD_FARO_URL` (1 MiB limit, 5s timeout, 202 fallback). |
| `GET/HEAD /` and `/*` (Work SPA) | `web.ts` | **Retained** | Core | Web browser Work UI | Static assets from `GUILD_WEB_DIST` with CSP/security headers and SPA `index.html` fallback (skips `/api/*`). Remove `/openai/v1` and `/anthropic/v1` bypasses. |
| `GET/HEAD /control` and `/control/*` (Control Center SPA) | `web.ts` | **Retained** | Core | `apps/desktop/src/views/thread/route.ts`, Web browser Control Center | Static assets from `GUILD_CONTROL_DIST` with SPA `index.html` fallback. |

### 1.3 Authentication, OIDC, pairing, and account preferences (`auth.ts`, `oidc.ts`)

| Method & Path | Source | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|---|
| `POST /api/v1/auth/bootstrap` | `auth.ts` | **Retired** | G04, U01 | None (legacy setup) | Replaced by automatic org creation (`GUILD_ORG_NAME`) and Keycloak `guild-admin` role on first OIDC sign-in. |
| `POST /api/v1/auth/login` | `auth.ts` | **Retired** | G04, U01 | `apps/desktop/src/lib/api/servers.ts` (to remove), `crates/app-server/src/cloud.rs` & `jsonrpc_loop.rs` (to remove) | Password sign-in retired; SSO-only through Keycloak OIDC. |
| `POST /api/v1/auth/logout` | `auth.ts` | **Retained** | G04 | `apps/desktop/src/lib/api/servers.ts`, `apps/control-center/src/ControlApp.tsx`, `crates/app-server/src/jsonrpc_loop.rs` | Revokes Guild session. |
| `POST /api/v1/auth/refresh` | `auth.ts` | **Retained** | G04 | `apps/desktop/src/lib/session.ts`, `crates/app-server/src/cloud.rs` | Rotates Guild session token after IdP credential validity check. |
| `GET /api/v1/auth/me` | `auth.ts` | **Retained** | G04, U01 | `apps/desktop/src/lib/api/servers.ts`, `apps/control-center/src/ControlApp.tsx`, `crates/app-server/src/cloud.rs` | Returns current member profile including Keycloak-synced role. |
| `POST /api/v1/auth/pair` | `auth.ts` | **Retained** | G04, G15 | `crates/app-server/src/cloud.rs` | Exchanges one-time pairing token for paired-Machine session. |
| `POST /api/v1/auth/pairing-tokens` | `auth.ts` | **Retained** | G15 | `apps/desktop/src/lib/api/folders.ts` | Mints one-time pairing code (`g1\|<url>\|<secret>`). |
| `GET /api/v1/auth/pairing-tokens` | `auth.ts` | **Retained** | G15 | Desktop pairing management | Lists active pairing tokens for current user. |
| `DELETE /api/v1/auth/pairing-tokens/:id` | `auth.ts` | **Retained** | G15 | Desktop pairing management | Revokes an unused pairing token. |
| `GET /api/v1/me/approval` | `auth.ts` | **Retained** | Core | `apps/desktop/src/lib/api/approvals.ts` | Reads user's default approval policy. |
| `PUT /api/v1/me/approval` | `auth.ts` | **Retained** | Core | Settings approval control | Updates user's default approval policy. |
| `PUT /api/v1/me/onboarded` | `auth.ts` | **Retained** | Core | `apps/desktop/src/lib/api/servers.ts` | Marks onboarding wizard completed. |
| `GET /api/v1/auth/oidc/status` | `oidc.ts` | **Retained** | G04 | `apps/desktop/src/components/web-login.tsx` | Reports configured OIDC status. |
| `GET /api/v1/auth/oidc/login` | `oidc.ts` | **Retained** | G04 | `apps/desktop/src/lib/oidc-login.ts` | Initiates PKCE/state Keycloak OIDC redirect. |
| `GET /api/v1/auth/oidc/callback` | `oidc.ts` | **Replaced** | G04, U01 | Keycloak redirect | Verifies refresh token + usable ID token before persisting identity link and issuing session; syncs `guild-admin` -> `admin` and `groups` -> `teams`/`team_members`; drops `onOidcLogin` native-schedule migration hook. |
| `GET /api/v1/admin/oidc` | `2cd1be6f:oidc.ts` | **Retired** | G04 | None | OIDC config is deployment env-driven only. |
| `PUT /api/v1/admin/oidc` | `2cd1be6f:oidc.ts` | **Retired** | G04 | None | OIDC config is deployment env-driven only. |
| `DELETE /api/v1/admin/oidc` | `2cd1be6f:oidc.ts` | **Retired** | G04 | None | OIDC config is deployment env-driven only. |

### 1.4 Organization, workspace settings, and managed kagent registry (`org.ts`)

| Method & Path | Source | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|---|
| `GET /api/v1/org` | `org.ts` | **Replaced** | G06, G19 | `apps/desktop/src/lib/api/settings.ts`, `crates/app-server/src/cloud.rs` | Returns `{name, logo_url, telemetry: true, remote_images}` plus configured Thread/Routine target Agent references. |
| `PUT /api/v1/org` | `org.ts` | **Retained** | G19 | `apps/desktop/src/lib/api/settings.ts` (Control Center panel restored) | Org admin edits workspace display name (max 100 bytes). |
| `PUT /api/v1/org/logo` | `org.ts` | **Retained** | G19 | `apps/desktop/src/lib/api/settings.ts` (Control Center panel restored) | Org admin uploads workspace logo (max 2 MiB; png/jpeg/webp/gif/svg). |
| `DELETE /api/v1/org/logo` | `org.ts` | **Retained** | G19 | `apps/desktop/src/lib/api/settings.ts` | Org admin clears workspace logo. |
| `GET /api/v1/orgs/:orgId/logo` | `org.ts` | **Retained** | G19 | Work & Control Center `<img>` tags | Public (unauthenticated) logo bytes endpoint. |
| `PUT /api/v1/org/telemetry` | `org.ts` | **Retired** | G19 | `apps/desktop/src/lib/api/settings.ts` (to remove) | Telemetry is always on; toggle and write path removed. |
| `PUT /api/v1/org/remote-images` | `2cd1be6f:org.ts` | **Retained** | G06 | Control Center org settings | Restored from `2cd1be6f` (or persisted org_kv override with `GUILD_REMOTE_IMAGES` default `auto`) to preserve/manage org remote-image policy. |
| `GET /api/v1/org/managed-assistant` | `org.ts` | **Replaced** | G05, G08, G19 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/ControlSettings.tsx` | Extended to return/manage default Thread target Agent and Routine target Agent alongside managed Agent prompt & Harness. |
| `PUT /api/v1/org/managed-assistant` | `org.ts` | **Replaced** | G05, G08, G19 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/ControlSettings.tsx` | Updates managed AgentTemplate prompt/Harness and configured Thread/Routine target Agents. |
| `GET /api/v1/org/assistant-registry` | `org.ts` | **Retained** | G19 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/ControlSettings.tsx` | Lists kagent Agents, Harnesses, and ModelConfigs. |
| `POST /api/v1/org/assistant-registry` | `org.ts` | **Retained** | G19 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/ControlSettings.tsx` | Provisions a Guild-managed kagent AgentTemplate + Agent. |
| `PUT /api/v1/org/assistant-registry` | `org.ts` | **Retained** | G19 | `apps/desktop/src/lib/api/settings.ts` | Updates availability override for a registered kagent Agent. |
| `GET /api/v1/org/assistant-registry/tool-catalog` | `org.ts` | **Retained** | G18, G19 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/AssistantTools.tsx` | Discovers managed Guild tool catalog and org MCP tools via Gateway. |
| `GET /api/v1/org/assistant-registry/:uid` | `org.ts` | **Retained** | G19 | `apps/desktop/src/lib/api/settings.ts` | Inspects one kagent Agent's spec, tools, hooks, and conditions. |
| `PUT /api/v1/org/assistant-registry/:uid` | `org.ts` | **Retained** | G19 | `apps/desktop/src/lib/api/settings.ts` | Updates display name for a registered kagent Agent. |
| `PUT /api/v1/org/assistant-registry/:uid/tools` | `org.ts` | **Retained** | G15, G18, G19 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/AssistantTools.tsx` | Updates MCP server tool bindings on a Guild-provisioned AgentTemplate. |
| `PUT /api/v1/org/assistant-registry/:uid/hooks` | `org.ts` | **Retained** | G19 | `apps/desktop/src/lib/api/settings.ts` | Updates memory hook flags (`firstPrompt`, `successfulTurn`). |

### 1.5 Admin users, teams, access, API keys, and org events (`admin.ts`, `teams.ts`, `access.ts`, `api-keys.ts`, `events.ts`)

| Method & Path | Source | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|---|
| `GET /api/v1/admin/users` | `admin.ts` | **Retained** | U01 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/settings/UsersSection.tsx` | Read-only directory of Keycloak-synced org members. |
| `POST /api/v1/admin/users` | `admin.ts` | **Retired** | U01 | `apps/control-center/src/settings/UsersSection.tsx` (remove write UI) | Keycloak owns user provisioning. |
| `PUT /api/v1/admin/users/:id` | `admin.ts` | **Retired** | U01 | `apps/control-center/src/settings/UsersSection.tsx` (remove write UI) | Keycloak `guild-admin` role owns admin privileges. |
| `DELETE /api/v1/admin/users/:id` | `admin.ts` | **Retired** | U01 | `apps/control-center/src/settings/UsersSection.tsx` (remove write UI) | Keycloak owns account lifecycle; IdP recheck revokes removed accounts. |
| `GET /api/v1/admin/teams` | `teams.ts` | **Retained** | U01 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/settings/TeamsSection.tsx` | Read-only list of Keycloak-synced teams. |
| `GET /api/v1/admin/teams/:id/members` | `teams.ts` | **Retained** | U01 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/settings/TeamsSection.tsx` | Read-only list of Keycloak-synced team members. |
| `POST /api/v1/admin/teams` | `teams.ts` | **Retired** | U01 | `apps/control-center/src/settings/TeamsSection.tsx` (remove write UI) | Keycloak `groups` own teams. |
| `PUT /api/v1/admin/teams/:id` | `teams.ts` | **Retired** | U01 | `apps/control-center/src/settings/TeamsSection.tsx` (remove write UI) | Keycloak `groups` own team names. |
| `DELETE /api/v1/admin/teams/:id` | `teams.ts` | **Retired** | U01 | `apps/control-center/src/settings/TeamsSection.tsx` (remove write UI) | Keycloak `groups` own team deletion. |
| `POST /api/v1/admin/teams/:id/members` | `teams.ts` | **Retired** | U01 | `apps/control-center/src/settings/TeamsSection.tsx` (remove write UI) | Keycloak `groups` own membership. |
| `DELETE /api/v1/admin/teams/:id/members/:userId` | `teams.ts` | **Retired** | U01 | `apps/control-center/src/settings/TeamsSection.tsx` (remove write UI) | Keycloak `groups` own membership. |
| `GET /api/v1/access/:kind/:id` | `access.ts` | **Retained** | G01, G02 | `apps/desktop/src/views/access/access-api.ts` | Reads sharing grants (`app`, `agent`). |
| `PUT /api/v1/access/:kind/:id` | `access.ts` | **Retained** | G01, G02 | `apps/desktop/src/views/access/access-api.ts` | Updates sharing grants (preserving Work vs Control Center boundary). |
| `GET /api/v1/access/people` | `access.ts` | **Retained** | G01, G02 | `apps/desktop/src/views/access/access-api.ts` | Lists org members for sharing picker. |
| `GET /api/v1/access/teams` | `access.ts` | **Retained** | G01, G02, U01 | `apps/desktop/src/views/access/access-api.ts` | Lists Keycloak-synced teams for sharing picker. |
| `POST /api/v1/admin/api-keys` | `api-keys.ts` | **Retained** | Core | Admin automation | Creates org-level API key. |
| `GET /api/v1/admin/api-keys` | `api-keys.ts` | **Retained** | Core | Admin automation | Lists org-level API keys. |
| `DELETE /api/v1/admin/api-keys/:id` | `api-keys.ts` | **Retained** | Core | Admin automation | Revokes org-level API key. |
| `POST /api/v1/api-keys` | `api-keys.ts` | **Retained** | Core | Member automation | Creates personal API key. |
| `GET /api/v1/api-keys` | `api-keys.ts` | **Retained** | Core | Member automation | Lists personal API keys. |
| `DELETE /api/v1/api-keys/:id` | `api-keys.ts` | **Retained** | Core | Member automation | Revokes personal API key. |
| `GET /api/v1/events` | `events.ts` | **Retained** | Core | Control Center audit/events | Lists recent 200 org events. |

### 1.6 Threads, turns, queue, approvals, compaction, and attachments (`chats.ts`, `attachments.ts`, `tool-artifacts.ts`, `preview-link.ts`)

| Method & Path | Source | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|---|
| `POST /api/v1/threads` | `chats.ts` | **Retained** | G05 | `apps/desktop/src/lib/api/chats.ts` | Creates a Thread bound to the configured default kagent Agent. |
| `POST /api/v1/chats` | `chats.ts` | **Retired** | U02 | `crates/app-server/src/cloud.rs` (update to `/api/v1/threads`) | Deprecated alias removed in 0.8.0. |
| `GET /api/v1/threads` | `chats.ts` | **Retained** | Core | `apps/desktop/src/lib/api/chats.ts` | Lists caller's active Threads. |
| `GET /api/v1/chats` | `chats.ts` | **Retired** | U02 | `crates/app-server/src/cloud.rs` (update to `/api/v1/threads`) | Deprecated alias removed in 0.8.0. |
| `GET /api/v1/threads/:id` | `chats.ts` | **Retained** | G05 | Desktop/CLI thread reads | Reads Thread metadata and events. |
| `GET /api/v1/chats/:id/thread` | `chats.ts` | **Retired** | U02 | `crates/app-server/src/cloud.rs` (update to `/api/v1/threads/:id`) | Deprecated alias removed in 0.8.0. |
| `GET /api/v1/threads/:id/events` | `chats.ts` | **Retained** | G05 | `apps/desktop/src/lib/thread-events.ts` | Paginated durable event history (`before`, `limit`). |
| `GET /api/v1/chats/:id/events` | `chats.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `GET /api/v1/threads/:id/context` | `chats.ts` | **Replaced** | G16 | Thread context query | Returns `{tokens, context_limit}` from active kagent Session A2A occupancy report (null when unreported); drops legacy Pi/model route fields. |
| `POST /api/v1/threads/:id/turns` | `chats.ts` | **Replaced** | G05, G11, G12, G13, G14 | `apps/desktop/src/lib/api/chats.ts` | Admits durable Turn command; supports `send_mode: "queue" \| "stop_and_send"` (retires `"steer"` and ignores/removes `model` override). |
| `POST /api/v1/gateway/chat` | `chats.ts` | **Retired** | G18, U02 | `crates/app-server/src/cloud.rs` (update CLI to `/api/v1/threads/:id/turns` without `--model`) | Legacy SSE chat alias removed in 0.8.0. |
| `POST /api/v1/threads/:id/stop` | `chats.ts` | **Retained** | G11 | `apps/desktop/src/lib/api/chats.ts` | Cancels active kagent Task and awaits terminal settlement. |
| `POST /api/v1/gateway/chat/:id/stop` | `chats.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `DELETE /api/v1/threads/:id/pending/:messageId` | `chats.ts` | **Retained** | G12 | `apps/desktop/src/lib/api/chats.ts` | **Remove** a pending queued input before placement. |
| `DELETE /api/v1/gateway/chat/:id/pending/:messageId` | `chats.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `POST /api/v1/threads/:id/pending/:messageId/steer` | `chats.ts` | **Replaced** | G11, G12, U02 | `apps/desktop/src/lib/api/chats.ts` (update to `/stop-and-send`) | Replaced by `POST /api/v1/threads/:id/pending/:messageId/stop-and-send` (cancels active Task, awaits settlement, dispatches selected input once). |
| `POST /api/v1/threads/:id/approvals/*` | `chats.ts` | **Retained** | G15 | `apps/desktop/src/lib/api/approvals.ts` | Delivers Member approval decision for pending tool call. |
| `POST /api/v1/gateway/chat/:id/approvals/*` | `chats.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `POST /api/v1/threads/:id/questions/:requestId` | `chats.ts` | **Retained** | Core | `apps/desktop/src/lib/api/approvals.ts` | Submits Member answers to an Agent question prompt. |
| `POST /api/v1/threads/:id/compact` | `chats.ts` | **Replaced** | G11 | `apps/desktop/src/lib/api/chats.ts` | Revalidates active Session Harness `guild.dev/compaction-command` annotation, sends literal syntax to same Session, persists compaction event only on confirmed outcome. |
| `POST /api/v1/gateway/chat/:id/compact` | `chats.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `GET /api/v1/threads/:id/compactions/:taskId` | `chats.ts` | **Retained** | G11 | Compaction status lookup | Reads compaction task outcome. |
| `POST /api/v1/threads/:id/project` | `chats.ts` | **Retained** | G13, G15 | Desktop project binding | Binds/unbinds a paired-Machine Project on a Thread. |
| `POST /api/v1/chats/:id/project` | `chats.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `GET /api/v1/threads/:id/approval` | `chats.ts` | **Retained** | Core | `apps/desktop/src/lib/api/approvals.ts` | Reads per-Thread approval mode. |
| `GET /api/v1/chats/:id/approval` | `chats.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `POST /api/v1/threads/:id/approval` | `chats.ts` | **Retained** | Core | `apps/desktop/src/lib/api/approvals.ts` | Sets per-Thread approval mode. |
| `POST /api/v1/chats/:id/approval` | `chats.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `POST /api/v1/threads/:id/read` | `chats.ts` | **Retained** | Core | REST read-mark fallback | Marks Thread read up to latest event seq. |
| `POST /api/v1/chats/:id/read` | `chats.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `PATCH /api/v1/threads/:id` | `chats.ts` | **Retained** | Core | `apps/desktop/src/lib/api/chats.ts` | Renames, pins, or archives a Thread (syncs manual title to kagent Session). |
| `PATCH /api/v1/chats/:id` | `chats.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `DELETE /api/v1/threads/:id` | `chats.ts` | **Retained** | Core | `apps/desktop/src/lib/api/chats.ts` | Soft-deletes a Thread. |
| `DELETE /api/v1/chats/:id` | `chats.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `POST /api/v1/sidebar/pins/:id/order` | `chats.ts` | **Retained** | Core | `apps/desktop/src/lib/api/chats.ts` | Reorders pinned sidebar Threads. |
| `GET /api/v1/threads/:chatId/agent` | `chats.ts` | **Retained** | G05 | Thread metadata lookup | Reads Thread's bound Agent metadata. |
| `POST /api/v1/threads/:chatId/agent` | `chats.ts` | **Retired** | G05 | None in default mode | Default mode has no Member Agent picker; target comes from Control Center setting. |
| `POST /api/v1/threads/:chatId/attachments` | `attachments.ts` | **Retained** | G14 | `apps/desktop/src/lib/api/chats.ts` | Uploads attachment bytes (max 64 MiB, including audio MIME types) to S3. |
| `POST /api/v1/chats/:chatId/attachments` | `attachments.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `GET /api/v1/threads/:chatId/attachments` | `attachments.ts` | **Retained** | G14 | Thread attachment list | Lists attachments on a Thread. |
| `GET /api/v1/chats/:chatId/attachments` | `attachments.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `GET /api/v1/attachments/:id` | `attachments.ts` | **Retained** | G14 | `apps/desktop/src/lib/api/chats.ts`, `use-preview-source.ts` | Streams attachment bytes (member auth or signed `?preview=` token). |
| `GET /api/v1/internal/hosted-files` | `attachments.ts` | **Retained** | G14 | Hosted kagent Actors (Actor JWT `guild-hosted-files`) | Lists all Thread attachments (current + earlier turns) and returns upload URL even on file-less turns. |
| `GET /api/v1/internal/hosted-files/:id` | `attachments.ts` | **Retained** | G14 | Hosted kagent Actors | Streams a Thread attachment to the active Actor. |
| `POST /api/v1/internal/hosted-files/:commandId` | `attachments.ts` | **Retained** | G14 | Hosted kagent Actors | Stages an Agent-produced output file onto the Thread (max 64 MiB). |
| `GET /api/v1/chats/:chatId/tool_artifacts` | `tool-artifacts.ts` | **Replaced** | U02 | Historical artifact list | Renamed to `GET /api/v1/threads/:chatId/tool_artifacts`. |
| `GET /api/v1/tool_artifacts/:id` | `tool-artifacts.ts` | **Retained** | G15 | `apps/desktop/src/lib/api/chats.ts`, `use-preview-source.ts`, `crates/app-server/src/cloud.rs` | Streams tool artifact bytes (member auth or signed `?preview=` token; pulled by paired Machine `fs.fetch_v1`). |
| `GET /api/v1/preview_link` | `preview-link.ts` | **Retained** | G14 | `apps/desktop/src/views/thread/preview/use-preview-source.ts` | Mints short-lived HMAC preview URL for `attachment` or `tool_artifact`. |

### 1.7 Agents, Routines, Runs, Inbox, and Coordinator (`agents.ts`)

| Method & Path | Source | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|---|
| `POST /api/v1/chats/:id/surface` | `agents.ts` | **Replaced** | U02 | `apps/desktop/src/views/thread/Thread.tsx` (update to `/api/v1/threads/:id/surface`) | Marks Thread surfaced in Work sidebar. |
| `POST /api/v1/assistant` | `agents.ts` | **Retained** | G05 | `apps/desktop/src/views/agents/agents-api.ts` | Opens Member's visible assistant Thread. |
| `POST /api/v1/agents/:id/sources/:source/events` | `agents.ts` | **Retired** | G10 | None (already 409 stub) | Coordinator retired. |
| `PUT /api/v1/agents/:id/coordination/pause` | `agents.ts` | **Retired** | G10 | None (already 409 stub) | Coordinator retired. |
| `POST /api/v1/agents/:id/coordination/:inputId/reevaluate` | `agents.ts` | **Retired** | G10 | None (already 409 stub) | Coordinator retired. |
| `POST /api/v1/agents/:id/work/:inputId/retry` | `agents.ts` | **Retired** | G10 | None (already 409 stub) | Coordinator retired. |
| `GET /api/v1/agents/:id/coordination` | `agents.ts` | **Retired** | G10 | None | Coordinator retired; historical rows preserved in PG. |
| `GET /api/v1/agents/tools` | `agents.ts` | **Retired** | G02, G19 | None | Legacy static tool label list; superseded by `/api/v1/org/assistant-registry/tool-catalog`. |
| `POST /api/v1/agents` | `agents.ts` | **Retired** | G19 | `apps/desktop/src/views/agents/agents-api.ts` (remove legacy creation) | New Agents are provisioned via `POST /api/v1/org/assistant-registry`. |
| `GET /api/v1/agents` | `agents.ts` | **Retained** | G05, G19 | `apps/desktop/src/views/agents/agents-api.ts`, Control Center | Lists historical/mapped Guild Agents for Control Center inspection. |
| `GET /api/v1/agents/:id` | `agents.ts` | **Retained** | G05, G19 | Control Center `AgentPage.tsx` | Reads one Guild Agent record. |
| `PATCH /api/v1/agents/:id` | `agents.ts` | **Replaced** | G03, G19 | `apps/desktop/src/views/agents/agents-api.ts`, Control Center `agent-settings.tsx` | Retains only runtime-effective Guild settings (e.g., `name`, `description`, `generative_ui`); removes no-op legacy `model`, `tools`, `resources`, and `integrations` fields. |
| `POST /api/v1/agents/:id/archive` | `agents.ts` | **Retained** | G05, G19 | `apps/desktop/src/views/agents/agents-api.ts` | Archives a legacy Guild Agent. |
| `POST /api/v1/agents/:id/restore` | `agents.ts` | **Retained** | G05, G19 | `apps/desktop/src/views/agents/agents-api.ts` | Restores an archived Guild Agent. |
| `DELETE /api/v1/agents/:id` | `agents.ts` | **Retained** | G05, G19 | `apps/desktop/src/views/agents/agents-api.ts` | Marks a legacy Guild Agent for deletion. |
| `GET /api/v1/agents/:id/export` | `agents.ts` | **Retained** | G05 | `apps/desktop/src/views/agents/agents-api.ts` | Exports historical Agent metadata/records. |
| `POST /api/v1/agents/:id/purge` | `agents.ts` | **Retained** | G19 | Admin cleanup | Purges a deleted legacy Guild Agent. |
| `GET /api/v1/agents/:id/files` | `2cd1be6f:agents.ts` | **Retired** | G13, G19 | None | Legacy Agent workspace file browser retired. |
| `GET /api/v1/agents/:id/files/content` | `2cd1be6f:agents.ts` | **Retired** | G13, G19 | None | Legacy Agent workspace file browser retired. |
| `GET /api/v1/agents/:id/files/download` | `2cd1be6f:agents.ts` | **Retired** | G13, G19 | None | Legacy Agent workspace file browser retired. |
| `POST /api/v1/agents/specialists` | `2cd1be6f:agents.ts` | **Retired** | G10 | None | Background specialist workers retired. |
| `GET /api/v1/agents/:id/threads` | `agents.ts` | **Retained** | G05 | `apps/desktop/src/views/agents/agents-api.ts`, Control Center | Lists historical/agent Threads. |
| `POST /api/v1/agents/:id/threads` | `agents.ts` | **Retired** | G05, U02 | `apps/desktop/src/views/agents/agents-api.ts` (use `/api/v1/threads`) | New Threads use `POST /api/v1/threads` targeting configured default kagent Agent. |
| `GET /api/v1/agents/:id/threads/:threadId` | `agents.ts` | **Retained** | G05 | Control Center inspection | Reads a Thread under an Agent. |
| `PATCH /api/v1/agents/:id/threads/:threadId` | `agents.ts` | **Retired** | U02 | None | Use `PATCH /api/v1/threads/:id`. |
| `POST /api/v1/agents/:id/threads/:threadId/turns` | `agents.ts` | **Retired** | G05, U02 | None | Use `POST /api/v1/threads/:id/turns`. |
| `POST /api/v1/agents/:id/turns` | `agents.ts` | **Retired** | G05, U02 | `apps/desktop/src/views/agents/agents-api.ts` (use `/api/v1/threads/:id/turns`) | Use `POST /api/v1/threads/:id/turns`. |
| `GET /api/v1/threads/:id/tree` | `agents.ts` | **Retained** | Core | Thread header tree lookup | Reads Thread tree facts. |
| `GET /api/v1/chats/:id/tree` | `agents.ts` | **Retired** | U02 | None | Deprecated alias removed in 0.8.0. |
| `GET /api/v1/chats/:id/subagents` | `agents.ts` | **Replaced** | U02 | Subagent tree lookup | Renamed to `GET /api/v1/threads/:id/subagents`. |
| `POST /api/v1/threads/:id/cancel` | `agents.ts` | **Retained** | Core | Child thread cancel action | Cancels an active child Thread. |
| `POST /api/v1/threads/:id/close` | `agents.ts` | **Retained** | Core | Child thread close action | Closes a child Thread. |
| `GET /api/v1/agents/:id/routines` | `agents.ts` | **Replaced** | G07, G08 | `apps/desktop/src/views/agents/agents-api.ts` (migrate to `/api/v1/routines`) | Replaced by `GET /api/v1/routines` (Member-owned recurring Routines). |
| `POST /api/v1/agents/:id/routines` | `agents.ts` | **Replaced** | G07, G08 | Routine create UI (migrate to `/api/v1/routines`) | Replaced by `POST /api/v1/routines` (recurring cron only; one-time reminders retired). |
| `GET /api/v1/agents/:id/routines/:rid` | `agents.ts` | **Replaced** | G07, G08 | Routine detail UI | Replaced by `GET /api/v1/routines/:id`. |
| `PATCH /api/v1/agents/:id/routines/:rid` | `agents.ts` | **Replaced** | G07, G08, G09 | `apps/desktop/src/views/agents/agents-api.ts` | Replaced by `PATCH /api/v1/routines/:id` (edit prompt/cron/timezone/delivery/enabled/pause/resume). |
| `DELETE /api/v1/agents/:id/routines/:rid` | `agents.ts` | **Replaced** | G07, G08 | Routine delete UI | Replaced by `DELETE /api/v1/routines/:id`. |
| `POST /api/v1/agents/:id/routines/:rid/run` | `agents.ts` | **Replaced** | G07, G08 | `apps/desktop/src/views/agents/agents-api.ts` | Replaced by `POST /api/v1/routines/:id/run` (Run now). |
| `POST /api/v1/agents/:id/routines/:rid/migrate` | `agents.ts` | **Retired** | G07 | `apps/desktop/src/views/agents/agents-api.ts` (remove) | Guild owns scheduling; native schedule migration retired. |
| `GET /api/v1/agents/:id/routines/:rid/delivery-chat` | `agents.ts` | **Replaced** | G07, G08 | `apps/desktop/src/views/agents/agents-api.ts` | Replaced by `GET /api/v1/routines/:id/delivery-chat`. |
| `GET /api/v1/agents/:id/routines/:rid/runs` | `agents.ts` | **Replaced** | G07, G08, G09 | `apps/desktop/src/views/agents/agents-api.ts` | Replaced by `GET /api/v1/routines/:id/runs`. |
| `GET /api/v1/agents/:id/runs` | `agents.ts` | **Retained** | G09 | `apps/desktop/src/views/agents/agents-api.ts` | Historical Agent runs reader. |
| `GET /api/v1/runs/:id` | `agents.ts` | **Retained** | G09 | `apps/desktop/src/views/agents/agents-api.ts` | Run detail + steps + thread link (used by Routine and Activity Run UI). |
| `GET /api/v1/runs/:id/children` | `agents.ts` | **Retained** | G09 | Run detail UI | Lists child runs of a run. |
| `GET /api/v1/activity` | `agents.ts` | **Retained** | G09 | Activity feed | Lists recent runs visible to caller. |
| `GET /api/v1/inbox` | `agents.ts` | **Retained** | Core | Work inbox | Lists Member's inbox notices. |
| `POST /api/v1/inbox/:id/read` | `agents.ts` | **Retained** | Core | Work inbox | Marks an inbox notice read. |
| `POST /api/v1/inbox/:id/unread` | `agents.ts` | **Retained** | Core | Work inbox | Marks an inbox notice unread. |
| `GET /api/v1/agents/:id/search` | `agents.ts` | **Retained** | G05 | Control Center search | Searches historical Agent threads. |

### 1.8 Apps (`apps.ts`)

| Method & Path | Source | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|---|
| `GET /api/v1/apps` | `apps.ts` | **Retained** | G01, G02 | Apps list initial paint | Lists Apps visible to caller (own + shared). |
| `GET /api/v1/apps/:id` | `apps.ts` | **Replaced** | G01 | `apps/desktop/src/views/apps/apps-api.ts` | Populates live `functions` list (viewer reach, class, confirm, granted) instead of empty array. |
| `GET /api/v1/apps/:id/page_link` | `apps.ts` | **Retained** | G01 | `apps/desktop/src/views/apps/apps-api.ts` | Mints signed iframe URL for App HTML bundle. |
| `GET /api/v1/apps/:id/page` | `apps.ts` | **Retained** | G01 | Sandboxed App iframe | Serves signed App HTML page with strict CSP. |
| `POST /api/v1/apps/:id/functions/:name` | `2cd1be6f:apps.ts` | **Retained** | G01 | `apps/desktop/src/views/apps/apps-api.ts` | Restored from `2cd1be6f`; executes App data function via supported Gateway MCP tool path with viewer reach, confirmation, remembered grants, rate budget, and audit. |
| `DELETE /api/v1/apps/:id/grants` | `apps.ts` | **Retained** | G01 | `apps/desktop/src/views/apps/apps-api.ts` | Revokes caller's remembered grants for this App. |
| `DELETE /api/v1/apps/:id` | `apps.ts` | **Retained** | G01, G02 | `apps/desktop/src/views/apps/apps-api.ts` | Deletes an App. |

### 1.9 Skills and Registry (`skills.ts`, `registry.ts`)

| Method & Path | Source | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|---|
| `POST /api/v1/skills` | `skills.ts` | **Retained** | G13 | `apps/desktop/src/views/skills/skills-api.ts`, `apps/control-center/src/skills/SkillEditor.tsx` | Creates/forks a Skill at v1. |
| `PUT /api/v1/skills/:slug` | `skills.ts` | **Retained** | G13 | `apps/desktop/src/views/skills/skills-api.ts`, `apps/control-center/src/skills/SkillEditor.tsx` | Publishes next version of a Skill. |
| `GET /api/v1/skills/activity` | `skills.ts` | **Retained** | G13 | `apps/desktop/src/views/skills/skills-api.ts`, `apps/control-center/src/skills/ActivityFeed.tsx` | Lists Skill lifecycle events. |
| `GET /api/v1/skills/teams` | `skills.ts` | **Retained** | G13, U01 | `apps/desktop/src/views/skills/skills-api.ts`, `apps/desktop/src/views/agents/agents-api.ts` | Lists caller's Keycloak-synced teams for Skill ownership. |
| `GET /api/v1/skills/installs` | `skills.ts` | **Retained** | G13 | `apps/desktop/src/views/skills/skills-api.ts`, `apps/desktop/src/lib/skills.ts` | Lists caller's installed Skills. |
| `GET /api/v1/skills` | `skills.ts` | **Retained** | G13 | `apps/desktop/src/views/skills/skills-api.ts` | Lists org Skill catalog. |
| `GET /api/v1/skills/sync-payload` | `skills.ts` | **Retained** | G13 | `crates/app-server/src/machine_link.rs` | Connect-time pull payload for paired Machine skill convergence. |
| `GET /api/v1/skills/:slug` | `skills.ts` | **Replaced** | G13, G17 | `apps/desktop/src/views/skills/skills-api.ts`, `apps/control-center/src/skills/SkillEditor.tsx` | Reads Skill detail; `read_stats` queried from PostgreSQL instead of ClickHouse. |
| `GET /api/v1/skills/:slug/source` | `skills.ts` | **Retained** | G13 | `apps/desktop/src/views/skills/skills-api.ts`, `apps/desktop/src/lib/skills.ts`, `SkillEditor.tsx` | Reads `SKILL.md` and supporting files for a version. |
| `POST /api/v1/skills/:slug/install` | `skills.ts` | **Retained** | G13 | `apps/desktop/src/views/skills/skills-api.ts` | Installs a Skill and triggers Machine `skills.sync_v1`. |
| `DELETE /api/v1/skills/:slug/install` | `skills.ts` | **Retained** | G13 | `apps/desktop/src/views/skills/skills-api.ts` | Uninstalls a Skill and triggers Machine `skills.sync_v1`. |
| `POST /api/v1/skills/:slug/pin` | `skills.ts` | **Retained** | G13 | `apps/desktop/src/views/skills/skills-api.ts` | Pins/unpins installed Skill version. |
| `POST /api/v1/skills/:slug/gate` | `skills.ts` | **Retained** | G13 | `apps/desktop/src/views/skills/skills-api.ts` | Admin gates/ungates a Skill. |
| `POST /api/v1/skills/:slug/unpublish` | `skills.ts` | **Retained** | G13 | `apps/desktop/src/views/skills/skills-api.ts` | Unpublishes a Skill. |
| `POST /api/v1/registry/:kind` | `registry.ts` | **Retained** | G13 | `crates/app-server/src/registry_client.rs`, `apps/control-center/src/settings/RegistrySection.tsx` | Publishes registry bundle (max 50 MiB). |
| `GET /api/v1/registry/:kind` | `registry.ts` | **Retained** | G13 | `apps/desktop/src/lib/api/settings.ts`, `crates/app-server/src/registry_client.rs` | Lists registry items (`skill`, etc.). |
| `GET /api/v1/registry/:kind/:slug` | `registry.ts` | **Retained** | G13 | `apps/desktop/src/lib/api/settings.ts` | Reads registry item metadata/versions. |
| `GET /api/v1/registry/:kind/:slug/:version/bundle` | `registry.ts` | **Retained** | G13 | `crates/app-server/src/machine_link.rs`, `registry_client.rs`, `skill_sync.rs` | Downloads skill bundle archive for Machine sync. |
| `POST /api/v1/registry/:kind/:slug/review` | `registry.ts` | **Retained** | G13 | `apps/desktop/src/lib/api/settings.ts` | Admin reviews a registry item. |
| `POST /api/v1/registry/:kind/:slug/install` | `2cd1be6f:registry.ts` | **Retired** | G13 | None | Superseded by `/api/v1/skills/:slug/install`. |

### 1.10 Machines, Projects, WebSocket, Push, and Releases (`machines.ts`, `machine-tools.ts`, `projects.ts`, `ws.ts`, `push.ts`, `releases.ts`)

| Method & Path | Source | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|---|
| `GET /api/v1/machines` | `machines.ts` | **Retained** | G15 | `apps/desktop/src/lib/api/machines.ts` | Lists caller's paired Machines with live online status. |
| `DELETE /api/v1/machines/:id` | `machines.ts` | **Retained** | G15 | `apps/desktop/src/lib/api/machines.ts` | Deauthorizes Machine, revokes paired session, displaces socket. |
| `POST /api/v1/machines/:id/fs` | `machines.ts` | **Retained** | G15 | `apps/desktop/src/lib/api/folders.ts` | Relays owner-scoped `fs_home` / `fs_list` to Machine socket for remote folder picker. |
| `POST /api/v1/internal/machine-tools` | `machine-tools.ts` | **Replaced** | G15 | Hosted kagent Actors (Actor JWT `guild-machine-tools`) | Expanded from `{project_status, project_read_text, project_write_text, project_execute}` to `{project_status, project_read, project_write, project_edit, project_exec}` with exact-byte/binary support and approval enforcement. |
| `POST /api/v1/internal/guild-tools` | New (restores `2cd1be6f` capabilities) | **Replaced** | G01–G02, G05, G13 | Hosted kagent Actors (Actor JWT `guild-tools`) | Replaces legacy in-process Pi tool host with Actor MCP server exposing `thread_history`, `thread_search`, App publish/inspect/update/share/call tools, and Skill search/install/publish tools. |
| `POST /api/v1/projects` | `projects.ts` | **Retained** | G13, G15 | `apps/desktop/src/lib/api/projects.ts` | Creates a paired-Machine Project. |
| `GET /api/v1/projects` | `projects.ts` | **Retained** | G13, G15 | `apps/desktop/src/lib/api/projects.ts` | Lists caller's Projects. |
| `PUT /api/v1/projects/:id` | `projects.ts` | **Retained** | G13, G15 | `apps/desktop/src/lib/api/projects.ts` | Updates/archives a Project. |
| `DELETE /api/v1/projects/:id` | `projects.ts` | **Retained** | G13, G15 | `apps/desktop/src/lib/api/projects.ts` | Deletes a Project. |
| `POST /api/v1/ws/ticket` | `ws.ts` | **Retained** | Core | `apps/desktop/src/lib/session.ts`, `crates/app-server/src/cloud.rs`, `machine_link.rs` | Mints single-use WS upgrade ticket bound to session and surface. |
| `GET /api/v1/ws` (HTTP Upgrade; also `/api/v1/work/ws`, `/api/v1/control/ws`) | `ws.ts` | **Retained** | Core | `apps/desktop/src/lib/socket-client.ts`, `crates/app-server/src/cloud.rs`, `machine_link.rs` | Member and paired-Machine WebSocket endpoint. |
| `GET /api/v1/push/config` | `push.ts` | **Retained** | Core | `apps/desktop/src/lib/api/settings.ts` | Returns VAPID public key. |
| `POST /api/v1/push/subscribe` | `push.ts` | **Retained** | Core | `apps/desktop/src/lib/api/settings.ts` | Registers Web Push subscription. |
| `POST /api/v1/push/unsubscribe` | `push.ts` | **Retained** | Core | `apps/desktop/src/lib/api/settings.ts` | Removes Web Push subscription. |
| `POST /api/v1/push/test` | `push.ts` | **Retained** | Core | `apps/desktop/src/lib/api/settings.ts` | Sends test Web Push notification. |
| `GET /api/v1/push/subscriptions` | `push.ts` | **Retained** | Core | `apps/desktop/src/lib/api/settings.ts` | Lists caller's push subscriptions. |
| `GET /api/v1/releases` | `releases.ts` | **Retained** | Core | `apps/desktop/src/lib/api/releases.ts` | Lists verified GitHub desktop artifacts for running build. |
| `GET /api/v1/releases/:id/download-url` | `releases.ts` | **Retained** | Core | `apps/desktop/src/lib/api/releases.ts` | Returns verified GitHub download URL. |
| `GET /api/v1/releases/:id/download` | `releases.ts` | **Retained** | Core | Browser download link | Redirects to verified GitHub artifact URL. |
| `GET /api/v1/updates/latest.json` | `releases.ts` | **Retained** | Core | Tauri auto-updater | Serves signed Tauri updater manifest for all four platforms. |

### 1.11 Analytics: Usage & Activity (`usage.ts`, `activity.ts`)

| Method & Path | Source | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|---|
| `GET /api/v1/usage` | `usage.ts` | **Replaced** | G17 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/settings/UsageSection.tsx` | Reads PostgreSQL token aggregates grouped by `user`, `team`, or `model` (replaces ClickHouse query; unknown counts distinct from zero; spend/quotas owned by Gateway). |
| `GET /api/v1/usage/series` | `usage.ts` | **Replaced** | G17 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/settings/UsageSection.tsx` | Reads PostgreSQL hourly/daily token series (replaces ClickHouse query). |
| `GET /api/v1/usage/summary` | `usage.ts` | **Replaced** | G17 | `apps/desktop/src/lib/api/settings.ts`, `apps/control-center/src/settings/UsageSection.tsx` | Reads PostgreSQL today/month token totals (replaces ClickHouse query). |
| `GET /api/v1/activity/conversations` | `activity.ts` | **Replaced** | G17 | `apps/desktop/src/views/agents/agents-api.ts`, `apps/control-center/src/agents/ActivityPage.tsx` | Reads PostgreSQL conversation history + PostgreSQL token/call/error totals (replaces ClickHouse join). |
| `GET /api/v1/activity/conversations/:id` | `activity.ts` | **Replaced** | G17 | `apps/desktop/src/views/agents/agents-api.ts`, `apps/control-center/src/agents/ActivityPage.tsx` | Reads PostgreSQL conversation detail + PostgreSQL aggregates. |

### 1.12 Personal MCP, LLM Proxy, Legacy Gateway, and Integrations (`user-mcp.ts`, `gateway.ts`, `openai.ts`, `anthropic.ts`, `integration-tools.ts`, `admin.ts`, `plugin-catalogs.ts`)

| Method & Path | Source | Disposition | Decision | Callers | Notes |
|---|---|---|---|---|---|
| `POST /api/v1/mcp/oauth/start` | `2cd1be6f:user-mcp.ts` | **Retained** | G18 | `apps/desktop/src/views/settings/sections/McpSection.tsx`, `lib/api/settings.ts` | Restored from `2cd1be6f`; starts Member personal MCP OAuth flow. |
| `POST /api/v1/mcp/oauth/complete` | `2cd1be6f:user-mcp.ts` | **Retained** | G18 | `apps/desktop/src/views/settings/sections/McpSection.tsx`, `lib/api/settings.ts` | Restored from `2cd1be6f`; completes Member personal MCP OAuth flow. |
| `POST /api/v1/mcp/probe` | `2cd1be6f:user-mcp.ts` | **Retained** | G18 | Personal MCP setup | Restored from `2cd1be6f`; probes an unsaved personal MCP URL with SSRF guard. |
| `GET /api/v1/mcp/servers` | `2cd1be6f:user-mcp.ts` | **Retained** | G18 | `apps/desktop/src/views/settings/sections/McpSection.tsx`, `lib/api/settings.ts` | Restored from `2cd1be6f`; lists Member's personal MCP connections. |
| `POST /api/v1/mcp/servers` | `2cd1be6f:user-mcp.ts` | **Retained** | G18 | `apps/desktop/src/views/settings/sections/McpSection.tsx`, `lib/api/settings.ts` | Restored from `2cd1be6f`; creates a personal MCP connection (encrypted secrets in PG). |
| `PATCH /api/v1/mcp/servers/:id` | `2cd1be6f:user-mcp.ts` | **Retained** | G18 | `apps/desktop/src/views/settings/sections/McpSection.tsx`, `lib/api/settings.ts` | Restored from `2cd1be6f`; updates personal MCP connection config/enabled state. |
| `DELETE /api/v1/mcp/servers/:id` | `2cd1be6f:user-mcp.ts` | **Retained** | G18 | `apps/desktop/src/views/settings/sections/McpSection.tsx`, `lib/api/settings.ts` | Restored from `2cd1be6f`; revokes and deletes a personal MCP connection. |
| `POST /api/v1/mcp/servers/:id/probe` | `2cd1be6f:user-mcp.ts` | **Retained** | G18 | Personal MCP detail | Restored from `2cd1be6f`; probes a saved personal MCP connection. |
| `GET /api/v1/mcp/servers/:id/tools` | `2cd1be6f:user-mcp.ts` | **Retained** | G18 | `apps/desktop/src/views/settings/sections/McpSection.tsx`, `lib/api/settings.ts` | Restored from `2cd1be6f`; lists discovered tools on a saved personal MCP connection. |
| `POST /api/v1/internal/personal-mcp` | New (0.8.0 Gateway route) | **Replaced** | G18 | Agent Gateway / Hosted kagent Actors | Member-filtered personal MCP aggregator endpoint routed through Agent Gateway; enforces per-Member credentials, tool namespacing, and revocation. |
| `GET /api/v1/models` | `gateway.ts` | **Retired** | G18, G19, U02 | Legacy model pickers (to remove) | Model routing is owned by kagent ModelConfig and Agent Gateway. |
| `GET /api/v1/gateway/models` | `gateway.ts` | **Retired** | G18, G19, U02 | None | Deprecated alias retired. |
| `GET /openai/v1/models` | `2cd1be6f:openai.ts` | **Retired** | G18 | External OpenAI clients (migrate to Agent Gateway) | Guild-owned LLM proxy retired completely; moved to Agent Gateway. |
| `POST /openai/v1/chat/completions` | `2cd1be6f:openai.ts` | **Retired** | G18 | External OpenAI clients (migrate to Agent Gateway) | Guild-owned LLM proxy retired completely; moved to Agent Gateway. |
| `POST /anthropic/v1/messages` | `2cd1be6f:anthropic.ts` | **Retired** | G18 | External Anthropic clients (migrate to Agent Gateway) | Guild-owned LLM proxy retired completely; moved to Agent Gateway. |
| `GET /api/v1/integrations` | `2cd1be6f:integration-tools.ts` | **Retired** | G18 | None | Direct integration HTTP script API retired. |
| `GET /api/v1/integrations/:slug/tools` | `2cd1be6f:integration-tools.ts` | **Retired** | G18 | None | Direct integration HTTP script API retired. |
| `POST /api/v1/integrations/:slug/tools/:tool` | `2cd1be6f:integration-tools.ts` | **Retired** | G18 | None | Direct integration HTTP script API retired. |
| `GET/POST/PUT/DELETE /api/v1/admin/gateway/providers*` (4 routes) | `2cd1be6f:gateway.ts` | **Retired** | G18, G19 | None | Agent Gateway owns provider credentials. |
| `GET/PUT/DELETE /api/v1/admin/gateway/routes*` (3 routes) | `2cd1be6f:gateway.ts` | **Retired** | G18, G19 | None | Agent Gateway owns model routes. |
| `GET/PUT /api/v1/admin/assistant-prompt`, `GET/PUT /api/v1/admin/approval-policy-prompt` (4 routes) | `2cd1be6f:admin.ts` | **Retired** | G19 | None | Superseded by `/api/v1/org/managed-assistant`. |
| `GET/POST/PUT/DELETE /api/v1/admin/integrations*` (14 routes in `registerAdminIntegrationRoutes`, unregistered in `register.ts`) | `admin.ts` (`2cd1be6f`) | **Retired** | G18, G19 | Dead helpers in `apps/desktop/src/lib/api/settings.ts` (remove) | Legacy Guild integration broker & secrets management retired. |
| `GET/POST/PUT/DELETE /api/v1/admin/integrations/catalogs*`, `/plugins/*`, `/traits*` (9 routes, unregistered in `register.ts`) | `plugin-catalogs.ts` (`2cd1be6f`) | **Retired** | G18, G19 | Dead helpers in `apps/desktop/src/lib/api/settings.ts` (remove) | Legacy plugin catalogs and trait bindings retired. |

---

## 2. WebSocket frames & PostgreSQL NOTIFY channels

Contract source: `protocol/socket.schema.json`, `apps/server/src/hub/protocol.ts`, `apps/server/src/hub/feed.ts`, and `apps/server/src/platform/notify.ts`.

### 2.1 `ClientFrame` variants (5)

| Tag (`type`) | Surfaces | Disposition | Decision | Notes |
|---|---|---|---|---|
| `ping` | Work, Control, Machine | **Retained** | Core | Cheap liveness check without DB revalidation; answered with `pong`. |
| `sync` | Work, Control | **Replaced** | G10, U02 | Remove `coordination_agent_id` field. Retain `chat_id` (Work), `run_id`, `activity_chat_id`, `activity_list` (Control). |
| `read` | Work | **Retained** | Core | Duplex read-cursor advance (`chat_id`). |
| `machine_response` | Machine | **Retained** | G15 | Correlated answer to `machine_request` (`request_id`, `ok`, `payload`, `error`). |
| `tool_result` | Machine | **Retained** | G15 | Correlated answer to `tool_dispatch` (`chat_id`, `call_id`, `content`, `is_error`, `meta`, `images`). |

### 2.2 `ServerFrame` variants (40)

| Tag (`type`) | `DEFERRED_UNTIL_SYNC` | Surfaces | Disposition | Decision | Notes |
|---|---:|---|---|---|---|
| `hello` | `false` | Work, Control, Machine | **Retained** | Core | First frame sent after WebSocket registration. |
| `displaced` | `false` | Work, Control, Machine | **Retained** | Core | Terminal notice on singleton machine slot takeover or shutdown. |
| `auth_required` | `false` | Work, Control, Machine | **Retained** | G04 | Terminal notice when session expires/revokes or IdP recheck revokes credentials. |
| `pong` | `false` | Work, Control, Machine | **Retained** | Core | Reply to client `ping`. |
| `error` | `true` | Work, Control, Machine | **Retained** | Core | Error inside sync bracket or rejected frame. |
| `tool_dispatch` | `false` | Machine | **Retained** | G15 | Dispatches paired-Machine tool call (`chat_id`, `call_id`, `name`, `arguments`, `workdir`). |
| `tool_cancel` | `false` | Machine | **Retained** | G15 | Cancels in-flight paired-Machine tool call (`call_id`). |
| `machine_request` | `false` | Machine | **Retained** | G13, G15 | Control-plane RPC to Machine (`capabilities`, `skills.sync_v1`, `fs_home`, `fs_list`). |
| `sync_begin` | `false` | Work | **Retained** | Core | Opens chat sync bracket; `SocketGate` holds deferred frames until `sync_done`. |
| `sync_done` | `false` | Work | **Retained** | Core | Closes chat sync bracket and flushes deferred frames in order. |
| `thread_list` | `false` | Work | **Retained** | Core | Full active chat list snapshot. |
| `chat_row` | `false` | Work (`features=chat_row`) | **Retained** | Core | Single-row chat list delta when row set/order is unchanged. |
| `archived_thread_list` | `false` | Work | **Retained** | Core | Archived chat list snapshot. |
| `chat_status` | `true` | Work | **Retained** | Core | `generating` boolean flip per `chat_id`. |
| `thread_events` | `false` | Work | **Retained** | G05, G11, G12 | Incremental durable rows appended during an active generation (includes restoration and compaction events). |
| `thread_state` | `false` | Work | **Replaced** | G11, G12, U02 | Add `compaction_available: boolean` (true only when active Session Harness advertises recognized `guild.dev/compaction-command`). Update `QueuedInput.mode` enum from `["steer", "queue"]` to `["stop_and_send", "queue"]`. Capture events + queue atomically so queued items never vanish during admission. |
| `live_frame` | `true` | Work | **Retained** | Core | Streaming delta envelope (`chat_id`, `generation_id`, `seq`, `machine_id`, `event: StreamEvent`). |
| `context_usage` | `true` | Work | **Replaced** | G16, U02 | Add `context_limit: integer \| null` from A2A occupancy extension; `tokens` is null when no valid active-Session reading exists (cleared on compaction or Session replacement). Remove legacy `usage_model` / `usage_model_alias` reliance on retired model routes. |
| `subagent_tree` | `true` | Work | **Retained** | Core | Subagent subtree nodes for a Thread. |
| `chat_tree` | `true` | Work | **Retained** | Core | Header tree facts for a Thread. |
| `project_list` | `false` | Work | **Retained** | G15 | Active and archived Member Projects. |
| `machine_list` | `false` | Work | **Retained** | G15 | Paired Machines list with live connected flags. |
| `machine_status` | `false` | Work | **Retained** | G15 | Immediate online/offline dot update per `machine_id`. |
| `workspace_identity` | `false` | Work, Control | **Replaced** | G05, G06, G19, U02 | `telemetry` is always `true`; `remote_images` carries active org/deployment policy (default `auto`). Remove `assistant_options` from default-mode payloads (no Member picker in default mode). |
| `member_profile` | `false` | Work, Control | **Retained** | G04, U01 | Caller's `UserInfo` (Keycloak-synced role, name, email, avatar, onboarded). |
| `model_list` | `false` | Work, Control | **Retired** | G18, G19, U02 | Model selection is owned by kagent ModelConfig / Agent Gateway; composer no longer picks models. |
| `org_event` | `true` | Work, Control | **Retained** | Core | Live org event row. |
| `skill_catalog` | `false` | Work, Control | **Retained** | G13 | Org Skill catalog plus caller's installs. |
| `app_list` | `false` | Work, Control | **Retained** | G01, G02 | Live list of Apps visible to caller. |
| `agent_list` | `false` | Work, Control | **Retained** | G05, G19 | Historical/managed Agent directory for Control Center. |
| `integration_access` | `false` | Control | **Retired** | G18, U02 | Legacy Guild integration catalog & per-member ceiling projection removed. |
| `agent_run` | `false` | Work, Control | **Retained** | G09 | Live Run status updates (Routine & Agent runs). |
| `agent_threads` | `false` | Work, Control | **Retained** | G05 | Agent thread list updates. |
| `agent_routines` | `false` | Work, Control | **Replaced** | G07, G08, U02 | Replaced by Member-owned `routine_list` frame (removes required `agent_id`, includes `paused`, `consecutive_failures`, `delivery_chat_id`, and latest runs). |
| `agent_coordination` | `false` | Control | **Retired** | G10, U02 | Coordinator retired; frame and `CoordinationSnapshot`/`CoordinationOutcome` defs removed. |
| `activity_run` | `false` | Control | **Retained** | G09, G17 | Selected Activity Run + durable steps + run counts. |
| `activity_run_unavailable` | `false` | Control | **Retained** | Core | Selected Activity Run inaccessible/missing. |
| `activity_conversation` | `false` | Control | **Retained** | G17 | Selected Activity Conversation snapshot with PostgreSQL totals. |
| `activity_list` | `false` | Control | **Retained** | G17 | Live Activity Conversation list backed by PostgreSQL aggregates. |
| `activity_list_unavailable` | `false` | Control | **Retained** | Core | Retry signal when Activity list query fails. |

### 2.3 `StreamEvent` variants inside `live_frame` (11)

| Variant (`type`) | Disposition | Decision | Notes |
|---|---|---|---|
| `delta` | **Retained** | Core | Assistant text chunk. |
| `thinking_delta` | **Retained** | Core | Explicitly published reasoning summary chunk. |
| `idle` | **Retained** | Core | Stream idle marker. |
| `done` | **Replaced** | G17 | Reports `message_id`, `tokens_in`, `tokens_out` (nullable/0 when harness does not report); `cost_usd` stays `0` or is dropped (Gateway owns spend). |
| `error` | **Retained** | Core | Turn error code + message. |
| `tool_call_delta` | **Retained** | Core | Streaming tool call argument fragment. |
| `tool_call_done` | **Retained** | Core | Completed tool call arguments. |
| `tool_started` | **Retained** | Core | Tool invocation start (`client` / `server`). |
| `tool_completed` | **Retained** | Core | Tool invocation completion. |
| `approval_requested` | **Retained** | G15 | Interactive Member approval card. |
| `approval_resolved` | **Retained** | G15 | Approval decision settlement. |

### 2.4 PostgreSQL `LISTEN`/`NOTIFY` channels (18 + internal barrier)

| Channel | Payload | Disposition | Decision | Consumer behavior in Go hub |
|---|---|---|---|---|
| `guild_thread_committed` | `chat_id` | **Retained** | Core | Incremental `thread_events` fan-out during active generation, else marks view dirty; updates chat list and Activity list. |
| `guild_turn_queue` | `chat_id` | **Retained** | G12 | Force-marks Thread view dirty so `thread_state.queue` updates immediately. |
| `guild_chat_status` | `{org_id, user_id, chat_id, generating}` | **Retained** | Core | Pushes `chat_status`, refreshes `chats` workspace part, marks view dirty. |
| `guild_workspace` | `{org_id, user_id, parts}` | **Retained** | Core | Serialized per-user workspace push (`identity`, `chats`, `archived`, `projects`, `machines`, `member`; drops `models` part). |
| `guild_workspace_identity` | `{org_id}` | **Retained** | G06, G19 | Broadcasts `workspace_identity` to all org sockets. |
| `guild_models` | `{org_id}` | **Retired** | G18, G19 | Model catalog push retired. |
| `guild_events` | `{org_id, event_id}` | **Retained** | Core | Broadcasts `org_event` to org sockets. |
| `guild_compaction` | `conversation_id` | **Retained** | G11 | Force-marks chat view dirty and refreshes `context_usage`. |
| `guild_activity_conversation` | `chat_id` | **Retained** | G17 | Refreshes watching Control Center `activity_conversation` + `activity_list`. |
| `guild_activity_list` | `{org_id}` | **Replaced** | G17 | Triggered by PostgreSQL usage/run commits instead of ClickHouse writes. |
| `guild_subagent_tree` | `chat_id` | **Retained** | Core | Pushes deduped `subagent_tree` and `chat_tree`. |
| `guild_agents` | `{org_id, agent_id}` | **Retained** | G05, G19 | Pushes `agent_list` (drops `integration_access` fan-out). |
| `guild_agent_runs` | `{org_id, agent_id, run_id, user_id}` | **Retained** | G09 | Pushes `agent_run` and `activity_run` + refreshes `activity_list`. |
| `guild_agent_routines` | `{org_id, agent_id, user_id}` | **Replaced** | G07, G08 | Replaced by `guild_routines` (`{org_id, user_id, routine_id}`) pushing Member-owned `routine_list`. |
| `guild_agent_threads` | `{org_id, agent_id, user_id}` | **Retained** | G05 | Pushes `agent_threads`. |
| `guild_agent_coordination` | `{org_id, agent_id}` | **Retired** | G10 | Coordinator retired. |
| `guild_skills` | `{org_id, user_id}` | **Retained** | G13 | Pushes `skill_catalog`. |
| `guild_apps` | `{org_id}` | **Retained** | G01, G02 | Pushes visibility-filtered `app_list`. |
| `guild_notify_barrier` | `uuid` token | **Retained** | Core | Internal commit-order synchronization barrier for deterministic integration tests. |

---

## 3. Paired-Machine dispatch ops

Sources: `apps/server/src/platform/http/machine-tools.ts`, `apps/server/src/machines/dispatch.ts`, `crates/app-server/src/machine_link.rs`, `crates/guild-core/src/tools/mod.rs`, and `protocol/socket.schema.json`.

### 3.1 Control-plane ops (`ServerFrame::MachineRequest` -> `ClientFrame::MachineResponse`)

| Op | Direction / Trigger | Disposition | Decision | Notes |
|---|---|---|---|---|
| `capabilities` | Server -> Machine | **Retained** | G15 | Returns `{"operations": [...]}` so server negotiates supported ops and surfaces actionable errors for older paired clients. |
| `fs_home` | `POST /api/v1/machines/:id/fs` -> Machine | **Retained** | G15 | Returns `{"home": "<path>"}` for remote Project folder picker. |
| `fs_list` | `POST /api/v1/machines/:id/fs` -> Machine | **Retained** | G15 | Lists absolute path directory entries (`{entries, truncated?}`, max 500) with UNC safety check. |
| `skills.sync_v1` | Skill install/pin/gate/unpublish -> Machine | **Retained** | G13 | Pushes skill bundle manifest for local convergence (connect-time pull remains `GET /api/v1/skills/sync-payload`). |

### 3.2 Tool-dispatch ops (`ServerFrame::ToolDispatch` -> `ClientFrame::ToolResult`, cancelled via `ToolCancel`)

| Wire op (`name`) | Current Hosted MCP Tool | 0.8.0 Hosted MCP Tool (G15) | Disposition | Decision | Notes |
|---|---|---|---|---|---|
| `fs.stat_v1` | `project_status` | `project_status`, `project_read` metadata | **Retained** | G15 | Returns `{exists, kind, size?, ...}` scoped to Project + skill read roots. |
| `fs.read_raw_v1` | Unused by `machine-tools.ts` | `project_read` (exact bytes / binary / large files) | **Retained** | G15 | Exact-byte base64 read up to `MAX_RAW_READ_BYTES` (supports binary/image files and staging into hosted attachments). |
| `fs.read_project_v1` | `project_read_text` | `project_read` (small UTF-8 fast path) | **Replaced** | G15 | Unified under `project_read` MCP tool; server selects `fs.read_raw_v1` (or `read_file` for paged text) to mirror local sandbox read behavior. |
| `fs.write_project_v1` | `project_write_text` | `project_write` (UTF-8 text) | **Replaced** | G15 | Unified under `project_write` MCP tool; requires exact-call approval (`claimKagentDispatch`) and Project write binding. |
| `fs.fetch_v1` | Unused by `machine-tools.ts` | `project_write` (binary transfer) | **Retained** | G15 | Stages binary payload as a Thread tool artifact and instructs paired Machine to pull bytes over authenticated HTTP (`GET /api/v1/tool_artifacts/:id`) and write inside Project. |
| `read_file` (`guild-core` builtin) | Unused by `machine-tools.ts` | `project_read` (paged text / image preview) | **Retained** | G15 | Already in `crates/guild-core/src/tools/fs.rs`; supports line offset/limit and image data URI output. |
| `write_file` (`guild-core` builtin) | Unused by `machine-tools.ts` | `project_write` / `project_edit` | **Replaced** | G15 | Extend `crates/guild-core/src/tools/fs.rs` (or dispatch targeted edit op `fs.edit_project_v1` / `edit_file`) to back `project_edit` with exact-call approval. |
| `execute` (`guild-core` builtin) | `project_execute` | `project_exec` | **Retained** | G15 | Runs command in bound Project workdir; requires `GUILD_ALLOW_SHELL_TOOLS=1`, passes `exec_policy_base.rules` static policy, and claims exact-call approval. Covers directory discovery (`ls`, `find`, `rg`). |

---

## 4. Background jobs, schedulers, and listeners

Sources: `apps/server/src/composition.ts`, `apps/server/src/hub/feed.ts`, `apps/server/src/platform/notify.ts`, `apps/server/src/platform/idp-recheck.ts`, `apps/server/src/harness/`, `apps/server/src/push/notifier.ts`, `apps/server/src/platform/http/ws.ts`, and `apps/server/src/platform/http/releases.ts`.

| Job / Loop | Current location | Cadence / Trigger | Disposition | Decision | Notes |
|---|---|---|---|---|---|
| **PostgreSQL LISTEN hub** (`NotifyHub`) | `platform/notify.ts` | Dedicated PG connection; reconnect backoff 250ms–5s | **Retained** | Core | One dedicated `pgx` LISTEN connection; triggers full subscriber resync on reconnect. |
| **Feed view coalescer & sweep** (`FeedForwarder`) | `hub/feed.ts` | `100ms` tick (quiet 1 tick / max 3 ticks); sweep every 300 ticks (30s) | **Retained** | Core | Coalesces burst Thread state writes and evicts cached views for disconnected owners. |
| **Agent state coalescer** (`AgentStateFeed`) | `hub/agent-state.ts` | Debounced timer per org/user + counts timeout | **Retained** | Core | Coalesces `agent_list`, `skill_catalog`, `app_list`, `activity_list` pushes. |
| **kagent Turn recovery & queue drain** (`KagentTurns.recover`) | `harness/kagent-turns.ts` | On server startup + per-chat drain | **Retained** | G05, G11, G12 | Reconciles `reconcileAllGenerating`, active kagent Tasks (by `kagent_task_id` or admission message ID), pending `stop_and_send` intent, queued chats, and unsynced Session titles. |
| **Managed kagent Agent bootstrap & registry poller** | `composition.ts` (`ensureGuildAgent`, `startAssistantRegistry`) | Startup + `10s` interval | **Retained** | G19 | Ensures managed AgentTemplate/Agent exist at boot; polls kagent registry readiness and notifies orgs on changes. |
| **kagent native Schedule reconciler & login auto-migration** (`KagentSchedules`) | `harness/kagent-schedules.ts`, `composition.ts` (`onOidcLogin`) | `30s` interval + on OIDC login | **Retired** | G07, G08 | Replaced by Guild-owned Routine scheduler; one-time cutover disables linked native schedules before Guild scheduling activates. |
| **Guild Routine scheduler** | Restored from `2cd1be6f:agents/scheduler.ts` | Durable poll loop (e.g. `15s` / next-due wakeup) | **Replaced** | G07, G08, G09 | Claims due recurring Routine occurrences durably in PostgreSQL (`FOR UPDATE SKIP LOCKED`), dispatches Tasks to configured Routine kagent Agent with stable occurrence ID, auto-denies approvals, posts failure notices, and auto-pauses after 3 consecutive failed scheduled runs. |
| **Activity-driven IdP recheck** (`IdpRecheck`) | `platform/idp-recheck.ts` | Triggered by HTTP/WS activity at most once per `GUILD_IDP_RECHECK_SECONDS` (default 900s) + on-demand admission refresh | **Retained** | G04, U01 | Replays encrypted refresh token under PG lock; rotates tokens, caches verified ID token, re-syncs Keycloak roles/groups on refresh, revokes all credentials on `invalid_grant`. |
| **Per-socket heartbeat & session watch** | `platform/http/ws.ts` | Ping every `5s` (10s timeout), `last_seen` DB refresh every `30s`, session check every `5s` | **Retained** | Core | Enforces liveness, refreshes Machine `last_seen`, and emits `auth_required` 60s before session expiry or on revocation. |
| **Web Push turn-end notifier** (`PushNotifier`) | `push/notifier.ts` | Async per turn-end with read grace delay | **Retained** | Core | Sends Web Push when Thread stays unread after grace period. |
| **Desktop release resolver cache** | `platform/http/releases.ts` | On-demand coalesced GitHub fetch (immutable on hit; `60s` retry backoff on error) | **Retained** | Core | Avoids per-client GitHub API bursts while retrying transient failures. |
| **ClickHouse `skill_reads` bootstrap & sinks** (`SkillReadSink`, `UsageSink`) | `composition.ts`, `platform/skill-reads.ts`, `platform/usage.ts` | Startup DDL + async HTTP inserts | **Retired** | G17 | All usage, activity, and skill read telemetry write directly to PostgreSQL; OTLP trace exporter (`TraceStore` OTLP path) is retained. |

---

## 5. Helm chart & environment variables

### 5.1 Helm chart templates (`deploy/kubernetes/guild/`)

| File | Kubernetes Resources | Disposition | Decision | 0.8.0 Changes |
|---|---|---|---|---|
| `Chart.yaml` | Helm chart metadata (`guild`) | **Retained** | Core | Maintain chart versioning policy. |
| `values.yaml` | Chart configuration surface | **Replaced** | G17, G18, U01 | Remove `data.clickhouseImage`; add Keycloak claim values (`oidc.rolesClaim`, `oidc.adminRole`, `oidc.groupsClaim`), `orgName`, and personal MCP / Guild tools Gateway route settings. |
| `templates/guild.yaml` | `Service/guild`, `Deployment/guild`, `NetworkPolicy/guild-egress` | **Replaced** | G17, G19, U01 | Remove `clickhouse` pod selector and port `8123` from `guild-egress` NetworkPolicy; inject `GUILD_OIDC_ROLES_CLAIM`, `GUILD_OIDC_ADMIN_ROLE`, `GUILD_OIDC_GROUPS_CLAIM`, `GUILD_ORG_NAME`, and `GUILD_KAGENT_MANAGED_GUILD_TOOLS` / `GUILD_KAGENT_PERSONAL_MCP` env vars; point Deployment image to Go server image. |
| `templates/data.yaml` | `Service/clickhouse`, `StatefulSet/clickhouse`, `Service/guild-objects`, `StatefulSet/guild-objects` | **Replaced** | G17 | **Retire** `Service/clickhouse` and `StatefulSet/clickhouse` completely. **Retain** `Service/guild-objects` and `StatefulSet/guild-objects` (RustFS S3). |
| `templates/agent-manager.yaml` | `ServiceAccount`, `Role`, `RoleBinding`, `ValidatingAdmissionPolicy`, `ValidatingAdmissionPolicyBinding` | **Retained** | G19 | Keep scoped kagent RBAC and admission policy restricting Guild to its own managed `Agent` and `AgentTemplate` resources. |
| `templates/kagent-ingress.yaml` | `NetworkPolicy/guild-kagent-controller` | **Retained** | Core | Keep direct controller ingress rule when `kagentControllerDirectIngress: true`. |
| `templates/managed-capabilities.yaml` | `ExternalName` Services, `HTTPRoute`s, `ReferenceGrant`, `RemoteMCPServer`s (`machine-tools`, `machine-tools-write`, `organization-mcp`), `EgressPolicy` (`hosted-files`) | **Replaced** | G01–G02, G05, G13–G15, G18 | Retain `machine-tools`, `hosted-files`, and `organization-mcp`; add Gateway `HTTPRoute` + `RemoteMCPServer` entries for `guild-tools` (`/api/v1/internal/guild-tools`) and member-filtered `personal-mcp` (`/api/v1/internal/personal-mcp`). |

### 5.2 Server environment variables (`apps/server/src/config.ts` & runtime)

| Variable | Default / Required | Disposition | Decision | Notes |
|---|---|---|---|---|
| `GUILD_BIND_ADDR` | `0.0.0.0:8080` | **Retained** | Core | HTTP/WS listen address. |
| `GUILD_LOG_LEVEL` | `info` | **Retained** | Core | Structured log level (`slog`). |
| `GUILD_DATABASE_URL` | `postgres://guild:guild@localhost:5432/guild` | **Retained** | G17 | Sole Guild database connection string. |
| `GUILD_POOL_MAX` | `10` | **Retained** | Core | PostgreSQL pool max connections. |
| `GUILD_MASTER_KEY_HEX` | Required (64 hex chars) | **Retained** | Core | 32-byte AES-256-GCM key for stored OIDC/MCP secrets. |
| `GUILD_JWT_SECRET` | Required | **Retained** | Core | HS256 secret for OIDC state, preview links, and App page links. |
| `NODE_ENV` | Optional (`production`) | **Replaced** | Core | Replaced in Go by `GUILD_DEV_MODE` (placeholder secrets rejected by default unless `GUILD_DEV_MODE=1`). |
| `GUILD_API_URL` | `http://localhost:8080` | **Retained** | G04 | Canonical public origin for OIDC redirect URI and links. |
| `GUILD_SELF_BASE_URL` | `http://127.0.0.1:<port>` | **Retained** | G13 | Loopback base URL for Skill bundle sync payloads. |
| `GUILD_S3_URL` | `http://localhost:9000` | **Retained** | G14 | S3-compatible object store endpoint. |
| `GUILD_S3_BUCKET` | `guild` | **Retained** | G14 | Object store bucket name. |
| `GUILD_S3_ACCESS_KEY_ID` | `minioadmin` | **Retained** | G14 | Object store access key. |
| `GUILD_S3_SECRET_ACCESS_KEY` | `minioadmin` | **Retained** | G14 | Object store secret key. |
| `GUILD_WEB_DIST` | `../desktop/dist` | **Retained** | Core | Work SPA static bundle directory. |
| `GUILD_CONTROL_DIST` | `../control-center/dist` | **Retained** | Core | Control Center SPA static bundle directory. |
| `GUILD_FARO_URL` | `http://host.docker.internal:12347/collect` | **Retained** | G19 | Upstream Faro collector URL (empty accepts & drops 202). |
| `GUILD_RELEASE_REPOSITORY` | Unset | **Retained** | Core | Public `owner/repo` for signed desktop releases and Tauri updates. |
| `GUILD_REMOTE_IMAGES` | `auto` | **Retained** | G06 | Default remote-image policy (`auto` \| `click` \| `never`). |
| `GUILD_ALLOW_SHELL_TOOLS` | `0` (`1` enables) | **Retained** | G15 | Enables paired-Machine `project_exec` tool. |
| `GUILD_CLIENT_TOOL_TIMEOUT_MS` | `300000` | **Retained** | G15 | Machine tool dispatch timeout. |
| `GUILD_EXEC_POLICY_RULES` | Bundled `exec_policy_base.rules` | **Retained** | G15 | Path to static shell command policy rules. |
| `GUILD_IDP_RECHECK_SECONDS` | `900` (`0` disables) | **Retained** | G04 | Interval for activity-driven OIDC refresh-token replay. |
| `GUILD_AGENT_MAX_DEPTH` | `3` | **Retained** | Core | Maximum subagent tree nesting depth. |
| `GUILD_AGENT_MAX_CHILDREN` | `16` | **Retained** | Core | Maximum child threads per node. |
| `GUILD_TRACE_PAYLOADS` | `1` (`0` redacts) | **Retained** | G19 | Controls message/tool content capture in OTLP spans. |
| `GUILD_OTLP_TRACE_USER_EMAIL` | `1` (`0` omits) | **Retained** | G19 | Controls user email attribute in OTLP spans. |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | Unset | **Retained** | G19 | Direct OTLP HTTP traces endpoint. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Unset | **Retained** | G19 | Base OTLP endpoint (appends `/v1/traces`). |
| `GUILD_OIDC_ISSUER` | Required in 0.8.0 | **Retained** | G04, U01 | Keycloak OIDC issuer URL (HTTPS or loopback HTTP). |
| `GUILD_OIDC_CLIENT_ID` | Required in 0.8.0 | **Retained** | G04, U01 | Keycloak OIDC client ID. |
| `GUILD_OIDC_CLIENT_SECRET` | Required in 0.8.0 | **Retained** | G04, U01 | Keycloak OIDC client secret. |
| `GUILD_OIDC_ROLES_CLAIM` | `realm_access.roles` | **Replaced** | U01 | New 0.8.0 Keycloak claim path (dot-separated) for role extraction (replaces local role writes). |
| `GUILD_OIDC_ADMIN_ROLE` | `guild-admin` | **Replaced** | U01 | New 0.8.0 Keycloak role name granting Guild `admin` role. |
| `GUILD_OIDC_GROUPS_CLAIM` | `groups` | **Replaced** | U01 | New 0.8.0 Keycloak claim name synced to Guild `teams` and `team_members`. |
| `GUILD_ORG_NAME` | `Guild` | **Replaced** | G04, G19, U01 | New 0.8.0 initial org display name for fresh SSO bootstrap (replaces `/api/v1/auth/bootstrap`). |
| `GUILD_CORPORATE_MCP_AUDIENCE` | Unset | **Retained** | G18 | RFC 8693 token-exchange audience for org MCP calls. |
| `GUILD_CORPORATE_MCP_SCOPE` | Unset | **Retained** | G18 | Optional scope for RFC 8693 MCP token exchange. |
| `GUILD_CORPORATE_MCP_GATEWAY_KEY` | Unset | **Retained** | G18 | Base64url gateway key for org MCP delegation. |
| `GUILD_CORPORATE_APPROVAL_ORIGIN` | Unset | **Retained** | G18 | HTTPS origin for corporate MCP approval delegation. |
| `GUILD_CORPORATE_APPROVAL_KEY` | Unset | **Retained** | G18 | Base64url key for corporate MCP approval delegation. |
| `GUILD_CORPORATE_APPROVAL_TOOLS` | Unset | **Retained** | G18 | JSON map of `ns/agent:tool` -> `connector/tool` approval bindings. |
| `GUILD_MCP_GATEWAY_URL` | Unset | **Retained** | G18 | Agent Gateway MCP endpoint URL. |
| `GUILD_MCP_ALLOWED_HOSTS` | `host.docker.internal` | **Retained** | G18 | Allowlisted hostnames for personal MCP SSRF check. |
| `GUILD_MCP_ALLOW_PRIVATE` | `0` (`1` allows) | **Retained** | G18 | Dev/test bypass for private IP checks on personal MCP URLs. |
| `GUILD_KAGENT_URL` | `http://kagent-controller.kagent.svc.cluster.local:8083` | **Retained** | G05 | kagent controller or admission Gateway base URL. |
| `GUILD_KAGENT_PERSONAL_AGENT` | `kagent/guild-assistant` | **Retained** | G05, G08 | Fallback kagent `namespace/name` when Control Center Thread/Routine target setting is unset. |
| `GUILD_KAGENT_MANAGED_AGENT` | Unset | **Retained** | G19 | Primary Guild-managed kagent `namespace/name`. |
| `GUILD_KAGENT_HARNESS` | Unset | **Retained** | G19 | Default kagent Harness name for managed Agent provisioning. |
| `GUILD_KAGENT_MODEL_CONFIG` | Unset | **Retained** | G19 | Default kagent ModelConfig name for managed Agent provisioning. |
| `GUILD_KAGENT_ORGANIZATION_MCP_SERVER` | Unset | **Retained** | G18, G19 | Organization `RemoteMCPServer` name in kagent namespace. |
| `GUILD_KAGENT_ORGANIZATION_MCP_URL` | Unset | **Retained** | G18, G19 | Organization MCP HTTP endpoint URL. |
| `GUILD_KAGENT_MANAGED_MACHINE_TOOLS` | Unset | **Retained** | G15 | Read-only machine-tools `RemoteMCPServer` name. |
| `GUILD_KAGENT_MANAGED_MACHINE_WRITE_TOOLS` | Unset | **Retained** | G15 | Write/exec machine-tools `RemoteMCPServer` name. |
| `GUILD_KAGENT_MANAGED_FILES_POLICY` | Unset | **Retained** | G14 | Hosted-files `EgressPolicy` name. |
| `GUILD_KAGENT_MANAGED_FILES_ORIGIN` | Unset | **Retained** | G14 | Cluster-internal hosted-files origin via Gateway. |
| `GUILD_HOSTED_FILES_ORIGIN` | Unset | **Retained** | G14 | External/fallback hosted-files origin for non-managed Agents. |
| `GUILD_KAGENT_AGENTS` | `{}` | **Retained** | G05 | Upgrade mapping JSON `{ "<guild-agent-uuid>": "ns/name" }` for legacy mapped Agents. |
| `GUILD_TITLE_MODEL_URL` | Unset | **Retained** | Core | Chat-completions URL (via Agent Gateway) for Thread title generation. |
| `GUILD_TITLE_MODEL` | Unset | **Retained** | Core | Model alias used for Thread title generation. |
| `GUILD_CLICKHOUSE_URL` | `http://localhost:8123` | **Retired** | G17 | ClickHouse dependency removed completely. |
| `GUILD_CLICKHOUSE_DATABASE` | `guild` | **Retired** | G17 | ClickHouse dependency removed completely. |
| `GUILD_CLICKHOUSE_USER` | `""` | **Retired** | G17 | ClickHouse dependency removed completely. |
| `GUILD_CLICKHOUSE_PASSWORD` | `""` | **Retired** | G17 | ClickHouse dependency removed completely. |
| `GUILD_DEFAULT_PLUGIN_CATALOG` | Unset | **Retired** | G18 | Legacy plugin catalogs retired. |

---

## 6. Go server package blueprint (`server/`)

Single Go module at `server/go.mod` producing one static binary (`guild-server`). Each package owns one domain box with clear boundaries and zero circular dependencies so parallel workstreams do not collide.

```text
server/
├── go.mod
├── go.sum
├── assets/
│   └── exec_policy_base.rules          # Embedded static shell-exec policy (G15)
├── migrations/                         # Embedded SQL migrations (0.7-compatible + 0.8 additive, amended.json)
├── cmd/
│   └── guild-server/
│       └── main.go                     # Entrypoint, signal lifecycle, wiring, graceful shutdown
└── internal/
    ├── config/                         # Env parsing (GUILD_*, OTEL_*), validation, defaults
    ├── crypto/                         # AES-256-GCM secrets, HS256 JWT/preview links, SHA-256, UUIDv7/v5
    ├── db/                             # pgxpool, migration runner, NotifyHub (LISTEN/NOTIFY)
    ├── s3/                             # S3-compatible object store (attachments, artifacts, logos, bundles)
    ├── telemetry/                      # Always-on OTel OTLP trace exporter + /faro/collect proxy (G19)
    ├── auth/                           # Keycloak OIDC login/callback/refresh, roles+groups sync (U01), IdpRecheck (G04), sessions, pairing tokens, API keys
    ├── org/                            # Org name/logo/remote-images (G06, G19), Thread/Routine kagent target settings (G05, G08), org events
    ├── access/                         # Resource grants (app/agent), people & synced-team lookup (G01–G02, U01)
    ├── projects/                       # Paired-Machine Projects CRUD (G13, G15)
    ├── machines/                       # Machine registry, MachineDispatch WS RPC/cancel/reconcile, execpolicy matcher, project_* Actor MCP server (G15)
    ├── hub/                            # WS tickets, HTTP upgrade, LiveHub, SocketGate (DEFERRED_UNTIL_SYNC), FeedForwarder, workspace/agent/routine snapshots
    ├── threads/                        # Threads store, durable event journal, FIFO/Remove/Stop-and-send Turn command queue (G11–G12), attachments, hosted-files (G14), tool artifacts, preview links, context occupancy (G16)
    ├── kagent/                         # A2A client + SSE projection, gRPC AgentIdentityService actor auth, K8s CRD client (Agent/AgentTemplate/Harness/ModelConfig/RemoteMCPServer), Turn admission/recovery/cancel/compact (G05, G11, G16), per-Turn system prompt assembly (OpenUI + Skills + AGENTS.md: G03, G13), title generation
    ├── apps/                           # Apps store, Gateway function execution + confirm/grants/revocation (/api/v1/apps/:id/functions/:name), signed iframe page, Actor MCP App authoring tools (G01–G02)
    ├── skills/                         # Skills catalog/versions/bundles/installs/pins/gates, PG read_stats (G17), skills.sync_v1 fan-out, automatic discovery/injection & Actor MCP publish tools (G13)
    ├── routines/                       # Member-owned Routines CRUD, durable cron scheduler + occurrence claim, unattended auto-deny, failure notices, 3-failure auto-pause, native-schedule cutover guard (G07–G09)
    ├── mcp/                            # Personal MCP CRUD, OAuth start/complete, probe/tools, SSRF guard, member-filtered Gateway endpoint (/api/v1/internal/personal-mcp), shared MCP client (G18)
    ├── mcptools/                       # Shared Actor MCP HTTP transport + /api/v1/internal/guild-tools (thread_history, thread_search, App & Skill tools: G01–G02, G05, G13)
    ├── analytics/                      # PostgreSQL Usage token aggregates (/api/v1/usage*), Activity conversations & totals (/api/v1/activity/conversations*), Run history (/api/v1/runs*) (G17)
    ├── push/                           # VAPID keys, Web Push subscriptions, turn-end grace-period notifier
    ├── releases/                       # Verified GitHub desktop release & Tauri updater manifest resolver with coalesced cache
    ├── web/                            # Work (/) and Control Center (/control) static SPA handler with CSP/cache headers
    └── httpapi/                        # HTTP mux, /api/v1/health, /api/v1/{work,control}/* surface contract middleware, CORS, JSON error envelope, body limits
```

### Package dependency rules

1. Foundation layer (`config`, `crypto`, `db`, `s3`, `telemetry`) imports only standard library and third-party drivers — never domain packages.
2. Identity and access layer (`auth`, `org`, `access`) depends only on foundation packages.
3. Execution and live-state layer (`hub`, `machines`, `projects`, `threads`, `kagent`) coordinates through narrow interfaces owned by the consumer package; `cmd/guild-server` wires concrete instances.
4. Product capability layer (`apps`, `skills`, `routines`, `mcp`, `mcptools`, `analytics`, `push`, `releases`) plugs into `threads`, `kagent`, `hub`, and `httpapi` without cross-capability imports (e.g., `apps` never imports `routines` or `skills`).
5. Transport layer (`httpapi`, `web`) binds HTTP/WS handlers to domain services and enforces uniform error envelopes, body limits, and surface prefixes.
