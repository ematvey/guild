# API examples

HTTP examples for the Guild Go server (`server/`). They assume the server runs
on `http://localhost:8080`. `$TOKEN` is a member session token obtained after
Keycloak OIDC sign-in (`GET /api/v1/auth/oidc/login`) or a personal/organization
API key (`/api/v1/api-keys`, `/api/v1/admin/api-keys`).

## Application contracts

| App | HTTP base | Live session |
| --- | --- | --- |
| Guild (Work web & desktop) | `/api/v1` | `POST /api/v1/ws/ticket` and `GET /api/v1/ws` |
| Guild Control Center | `/api/v1/control` | `POST /api/v1/control/ws/ticket` and `GET /api/v1/control/ws` |

Guild serves chat, projects (each with its cloud Space workspace and optional
paired-machine folder), standalone spaces, machine use and pairing, approvals,
member app use, skill installation, personal MCP connections, and personal
routines. Control Center serves Harness, Profile, and Integration
configuration, organization and Space settings (`space_creation_policy`,
embedding/rerank/OCR routes, quotas), registry reviews, skill publishing,
usage, and activity. Identity and the catalog operations used
by both clients have an address in each contract. Each route applies the
permissions of the same signed-in member. The Guild client sends
`X-Guild-Client-Surface: guild` on member requests to select its contract.
Control Center routes are registered under `/api/v1/control`.

A socket ticket is valid on its issuing contract. Work receives chat, project,
space, machine, routine, app, and skill state. Control Center receives management
state (including Space metadata and ingestion updates) and selected Activity views. The `WorkClientFrame`, `WorkServerFrame`,
`ControlClientFrame`, and `ControlServerFrame` definitions in
[the socket schema](../protocol/socket.schema.json) specify the frames each
contract accepts and sends.

Existing desktop builds can still use `/api/v1/work`. Native engine and
external callers can use `/api/v1` without a surface header. The examples below
use those root endpoints.

## Headless client

The Rust engine binary (`client/Cargo.toml`) is also a CLI. Generate a pairing
code in **Settings → Connect desktop app** after signing in via Keycloak SSO,
then pair and chat through a running desktop app or `guild-app-server daemon`:

```bash
cargo run --manifest-path client/Cargo.toml -p guild-app-server -- \
  login --code 'g1|https://guild.example.com|<secret>'
cargo run --manifest-path client/Cargo.toml -p guild-app-server -- \
  chat "hello"
```

The Thread's Profile model route selects the model.

## Hosted Turns

Send messages to `POST /api/v1/threads/:id/turns`. The Thread's Profile selects
the Harness and model route. Per-Turn Agent overrides are refused; configure the
organization's default Thread Profile in Control Center. For retries, send the
same `user_message_id` and request body.

## Thread search

`GET /api/v1/threads/search` searches the authenticated Member's non-deleted,
non-internal Threads and message text with indexed PostgreSQL full-text search
(English and Russian stemming plus exact-identifier tokenization) and Thread
title matching:

```bash
curl "http://localhost:8080/api/v1/threads/search?q=PROJ-263&limit=15" \
  -H "authorization: Bearer $TOKEN"
```

Optional query parameters: `limit` (default 15, max 30), `project_id` (UUID),
`after` (RFC 3339), and `before` (RFC 3339). Responses return
`{"hits": [...], "truncated": bool}` where each hit carries `chat_id`,
`chat_title`, `seq`, `type`, `ts`, `snippet`, `archived`, and `project_id`.

## Global search

`GET /api/v1/search` runs federated, ACL-enforced search across all Guild items
visible to the authenticated Member: Threads and message text (`chat`),
Projects (`project`), Spaces (`space`), Space and Project workspace documents
(`space_doc`), Apps (`app`), Scheduled tasks (`routine`), Skills (`skill`), and
Connections (`connection`, covering both Gateway integrations and personal
custom MCP servers):

```bash
curl "http://localhost:8080/api/v1/search?q=nebula&types=chat,space,space_doc&limit=10" \
  -H "authorization: Bearer $TOKEN"
```

Optional query parameters: `types` (comma-separated list of kinds; defaults to
all kinds) and `limit` (per-kind cap; default 6 when searching all kinds, 20
when filtering to one or two kinds, max 50). Responses return
`{"query": "...", "hits": [...], "counts": {...}, "truncated": bool}`.

## Conversation recall

Hosted conversation recall is pull-only via `guild-tools` (`recent_threads`,
`thread_search`, and `thread_history` supporting `before_seq`, `after_seq`,
`around_seq`, and `role`) when enabled on the Profile.

## Routines

Routines are Member-owned recurring cron schedules managed under
`/api/v1/routines`. Guild stores schedules and claims due occurrences durably
in PostgreSQL, dispatches them through the organization's configured Routine
Profile (or a Routine-specific Profile), and delivers output to the Routine's
linked Thread (or a new Thread when configured).

```bash
curl -X POST http://localhost:8080/api/v1/routines \
  -H "authorization: Bearer $TOKEN" -H 'content-type: application/json' \
  -d '{"name":"digest","schedule":"0 9 * * 1-5","timezone":"UTC","prompt":"Digest the inbox."}'
# pause, resume, run now, and inspect history or delivery chat:
curl -X POST http://localhost:8080/api/v1/routines/$ROUTINE/pause -H "authorization: Bearer $TOKEN"
curl -X POST http://localhost:8080/api/v1/routines/$ROUTINE/resume -H "authorization: Bearer $TOKEN"
curl -X POST http://localhost:8080/api/v1/routines/$ROUTINE/run -H "authorization: Bearer $TOKEN"
curl http://localhost:8080/api/v1/routines/$ROUTINE/runs -H "authorization: Bearer $TOKEN"
curl http://localhost:8080/api/v1/routines/$ROUTINE/delivery-chat -H "authorization: Bearer $TOKEN"
```

`GET /api/v1/routines` lists the Member's Routines, `GET /api/v1/routines/:id`
reads one, `PATCH /api/v1/routines/:id` updates its name, schedule, timezone,
prompt, Profile, or delivery mode, and `DELETE /api/v1/routines/:id` removes
it. Three
consecutive failed scheduled runs automatically pause the Routine and post a
failure notice to its delivery Thread. Read-only compatibility aliases remain
available at `GET /api/v1/agents/:agentId/routines*`.

## SSO (Keycloak OIDC)

Configure the deployment's OIDC issuer, client ID, client secret, admin role,
and groups claim as described in
[deployment configuration](deploy-nuances.md#oidc-sign-in-keycloak-sso).
Browser sign-in starts at `GET /api/v1/auth/oidc/login`. The callback
(`/api/v1/auth/oidc/callback`) verifies the signed ID token and refresh token,
provisions or updates the Member, syncs Keycloak roles and `groups` (Teams),
and issues a session.

## Attachments

`POST /api/v1/threads/{id}/attachments?filename=…` (raw body) uploads. List and
org-scoped download go through `/api/v1/attachments/{id}`. Bytes live in
S3-compatible object storage.

## Spaces and Project linking

Spaces (`/spaces/...`) share one API, durable Restate ingestion, and hybrid RAG
engine (`pgvector` + FTS + `pg_trgm` + optional reranking), and link into
Projects via `project_spaces`:

```bash
# List and create Spaces (subject to org space_creation_policy):
curl http://localhost:8080/api/v1/spaces -H "authorization: Bearer $TOKEN"
curl -X POST http://localhost:8080/api/v1/spaces \
  -H "authorization: Bearer $TOKEN" -H 'content-type: application/json' \
  -d '{"name":"Engineering Handbook","description":"Shared technical docs"}'

# Manage a Space's Access list (org read, team/user read or edit):
curl -X PUT http://localhost:8080/api/v1/access/space/$SPACE_ID \
  -H "authorization: Bearer $TOKEN" -H 'content-type: application/json' \
  -d '{"entries":[{"subject":"org","level":"read"}]}'

# Link a Space to a Project (strict Space ACLs; optionally share with Project members):
curl -X POST http://localhost:8080/api/v1/projects/$PROJECT_ID/spaces \
  -H "authorization: Bearer $TOKEN" -H 'content-type: application/json' \
  -d "{\"space_id\":\"$SPACE_ID\"}"

# Create a Project with initial Space and local folder links (either list may be empty):
curl -X POST http://localhost:8080/api/v1/projects \
  -H "authorization: Bearer $TOKEN" -H 'content-type: application/json' \
  -d "{\"name\":\"Research\",\"space_ids\":[\"$SPACE_ID\"],\"local_folder_root_ids\":[\"$ROOT_ID\"]}"

# Link one of your own approved local folders to a Project (owner sees path and Machine; others see a stub):
curl -X POST http://localhost:8080/api/v1/projects/$PROJECT_ID/local-folders \
  -H "authorization: Bearer $TOKEN" -H 'content-type: application/json' \
  -d "{\"root_id\":\"$ROOT_ID\"}"

# Unlink your own local folder from a Project:
curl -X DELETE http://localhost:8080/api/v1/projects/$PROJECT_ID/local-folders/$ROOT_ID \
  -H "authorization: Bearer $TOKEN"
```

Spaces store folders, immutable versioned files in S3, collaborative Markdown
pages with per-author unpublished drafts in PostgreSQL and named checkpoints,
inline `guild-asset://` images, and regular
`/spaces/<space_id>/doc/<document_id>` wiki-links with automatic backlinks. All
accessible Spaces are searchable by Agents automatically and default to
`agent_writable = false`; linked Spaces are highlighted on Turns in that
Project. Hosted Agents access permitted Spaces through
`/api/v1/internal/guild-tools` (`spaces_list`, `spaces_search` scoped optionally by `space_id`, `space_ids`, or `document_ids`,
`space_list_documents`, `space_read_document`, `space_create_document`,
`space_update_document`, `space_create`, `project_link_space`), and live metadata, access, and ingestion updates push over Core NATS
(`guild.notify.guild_spaces`) as `space_list` and `space_event` member-socket
frames.

## Skills and Registry

Skills are published and managed under `/api/v1/skills*` and
`/api/v1/registry/{kind}*`. Organization Integrations and model routes are
configured in Guild Gateway, and Members manage personal MCP connections under
`/api/v1/mcp/servers`.

## External MCP server and OAuth

The Guild MCP endpoint is `https://<origin>/mcp`. It serves the Member's
integration tools and the read-only Guild tools through Guild Gateway. External
clients use Guild as the OAuth 2.1 authorization server with PKCE and Dynamic
Client Registration:

- `GET /.well-known/oauth-authorization-server` and
  `GET /.well-known/oauth-protected-resource/mcp` publish the OAuth metadata.
  The authorization endpoint is `https://<origin>/oauth/authorize`, served by
  the Guild client.
- `POST /oauth/register` registers a client with `redirect_uris`,
  `client_name`, and `token_endpoint_auth_method` (`none`,
  `client_secret_basic`, or `client_secret_post`).
- `GET /api/v1/oauth/authorize/context` validates the authorization request for
  the signed-in Member and returns `client_name`, `scope`, and `redirect_uri`.
  Invalid requests return `400` with `error` and `error_description`.
- `POST /api/v1/oauth/authorize/decision` accepts the same fields as JSON plus
  `approve` and returns `redirect_url`. The URL carries `code` and `state`, or
  `error=access_denied`; every authorization response carries `iss`. Both
  consent endpoints require a Member session and set `Cache-Control: no-store`.
  Both accept an optional `resource` parameter: absent or exactly
  `https://<origin>/mcp` is valid; any other value returns
  `400 invalid_target`.
- `POST /oauth/token` exchanges a single-use authorization code or rotates a
  refresh token. Replaying a rotated, revoked, or expired refresh token revokes
  its whole family.
- `POST /oauth/revoke` revokes a token and its whole family.

Members manage connected clients under `/api/v1/mcp/server`:

```bash
curl http://localhost:8080/api/v1/mcp/server \
  -H "authorization: Bearer $TOKEN"
```

The response carries `endpoint_url`, `oauth_issuer`, `scope`, and the active
`clients` (`id`, `client_name`, `created_at`, `last_used_at`). Revoke one client
for the Member with:

```bash
curl -X DELETE http://localhost:8080/api/v1/mcp/server/clients/$CLIENT_ID \
  -H "authorization: Bearer $TOKEN"
```

The agent tool surface also includes:

- `POST /internal/mcp/guild-tools` — Guild's read-only tools for external MCP
  callers, authenticated with the internal key and Member identity headers.
- `GET /internal/mcp/skills` and `GET /internal/mcp/skills/file` — published
  Organization Skills and their bundle files for the MCP Skills extension.
  Each served `SKILL.md` has normalized frontmatter with a valid Agent Skills
  `name` and a `description`; the listed `SKILL.md` digest and size match the
  served bytes, and entry frontmatter equals the parsed served `SKILL.md`.

## Org events

Events are written to the `events` table and fanned out over Core NATS
(`guild.notify.guild_events`) to the member WebSocket as `org_event` frames.
`GET /api/v1/events` returns the latest 200.

## Queue a message while a Thread is busy

`POST /api/v1/threads/:chatId/turns` accepts the message with `queued: true` and
`status: "pending"` if another hosted Turn owns the Thread. Guild dispatches
waiting commands in FIFO arrival order. Retry a delivery with the same
`user_message_id` to receive the command's current status. The member
WebSocket's `thread_state` carries the queue.
`DELETE /api/v1/threads/:chatId/pending/:messageId` withdraws a waiting command,
and `POST /api/v1/threads/:chatId/pending/:messageId/stop-and-send` cancels the
active Turn and dispatches the selected command next.

## Wire types

`protocol/*.schema.json` is the contract. The TypeScript types are hand-written
from it in `packages/wire`, the Rust types in `client/crates/protocol/src`, and
the Go types in `server/pkg/hub/`. Nothing generates one side from another.

## Desktop release

`GET /api/v1/updates/latest.json` serves the public Tauri manifest for the
version and source commit embedded in the running Go server. Guild validates
the exact tag in `GUILD_RELEASE_REPOSITORY` and serves HTTP 204 when it cannot
verify the complete release. The stable or develop channel follows the deployed
version. An explicit query for the other channel returns no release.

The authenticated release listing and download routes expose metadata and
GitHub download URLs for the same deployment.

## Answer a Task decision

A Task's `open_decisions` lists public questions awaiting an answer. A Member
with Task write access can answer one using the assignment and comment IDs
from the same entry.

```sh
curl -fsS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "$(jq -n --arg assignment "$ASSIGNMENT" --arg question "$QUESTION" \
    '{decision_assignment_id:$assignment,parent_comment_id:$question,body:"Exclude trials."}')" \
  "http://localhost:8080/api/v1/tasks/$TASK/comments"
```

A successful response returns the public reply with status 201. A stale
assignment or an already answered question returns 409 (`decision_closed`)
without posting a second comment. Ordinary threaded replies omit
`decision_assignment_id`. The first human reply to an open question answers it.

## Native directory

When `GET /api/v1/auth/providers` returns `native: true`, send `email` and
`password` as JSON to `POST /api/v1/auth/login`. Use the returned `token` as a
session bearer. A native admin session can use these routes under `/api/v1/admin`.

| Method and path | Input |
| --- | --- |
| POST /users | email, password, optional name and role |
| PUT /users/{id} | name, role, active or replacement password |
| DELETE /users/{id} | Deactivate the account |
| POST /teams or PUT /teams/{id} | name |
| DELETE /teams/{id} | Delete a team |
| POST /teams/{id}/members | user_id |
| DELETE /teams/{id}/members/{userId} | Remove a member |

The admin socket sends the user and team lists in `admin_identity.directory`.

## Swarm idle events

`GET /api/v1/swarm-instances/{instanceID}/idle` returns the current idle
event or `{}` when there is no current handoff. Assigned instances require
Task read access. Direct instances require Team membership. The event has
`event` (`swarm.idle`), `id`, `instance_id`, `idle_at`, and nullable
`controller_status`, `task_id` and `task_status`. External controllers
deduplicate on `id`. A coordinator's card status event carries
`metadata.swarm_event_id` and `metadata.status`. Idle alone establishes
no outcome.
