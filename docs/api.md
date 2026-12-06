# API examples

HTTP examples for the org server. They assume the server runs on
`http://localhost:8080`. `$TOKEN` is a member session token from
`POST /api/v1/auth/login`.

## Application contracts

| App | HTTP base | Live session |
| --- | --- | --- |
| Guild, including the desktop webview | `/api/v1` | `POST /api/v1/ws/ticket` and `GET /api/v1/ws` |
| Guild Control Center | `/api/v1/control` | `POST /api/v1/control/ws/ticket` and `GET /api/v1/control/ws` |

Guild serves chat, projects, machine use and pairing, approvals, member app use, skill installation, and personal routines. Control serves Agent access and configuration, integration and registry management, skill publishing, usage and activity. Identity and the catalog operations used by both clients have an address in each contract. Each route applies the permissions of the same signed-in member. The Guild client sends `X-Guild-Client-Surface: guild` on member requests to select its contract. Control Center routes are registered under their own prefix.

A socket ticket is valid on its issuing contract. Work receives chat, project and machine state. Control receives management state and selected Activity views. Both receive the member, workspace, models, agents, Apps and skills relevant to their surfaces. The `WorkClientFrame`, `WorkServerFrame`, `ControlClientFrame`, and `ControlServerFrame` definitions in [the socket schema](../protocol/socket.schema.json) specify the frames each contract accepts and sends.

Existing desktop builds can still use `/api/v1/work`. Native engine and external callers can use `/api/v1` without a surface header. The examples below use those root endpoints. OpenAI- and Anthropic-compatible requests retain their gateway addresses.

## Headless client

The engine binary is also a CLI. It logs in and chats without the GUI:

```bash
cargo run -p guild-app-server -- login --url http://localhost:8080 \
  --email admin@example.org --password '<password>'
cargo run -p guild-app-server -- chat --model gpt-4o-mini "hello"
```

## Hosted Turns

Send messages to `POST /api/v1/threads/:id/turns` with an optional
`agent_id` to select the Agent on an unbound Thread. The mapped kagent Agent
selects the model. Clients may omit `model`. For retries, send the same
`user_message_id` and request body, including the model string if supplied.

## Agent memory

An Agent manager can publish a note to a shared Agent. The document ID is a UUID. Reusing it replaces that note. The request accepts nonempty UTF-8 text up to 16 KiB.

- `PUT /api/v1/agents/:id/memory/:documentId` accepts `{"content":"Note to share with members who use this agent."}` and returns the document ID.
- `DELETE /api/v1/agents/:id/memory/:documentId` removes the note and returns `204`.

A Member with Agent use access can retain a private note with the same request body and response. The authenticated Member owns the bank.

- `PUT /api/v1/agents/:id/private-memory/:documentId` saves a private note.
- `DELETE /api/v1/agents/:id/private-memory/:documentId` removes a private note.

Hosted Turns can recall private and published notes after Guild verifies Agent access. Sending a Turn message alone does not retain it in Hindsight.

## Agent routines

A new Routine uses `kind: "cron"` and belongs to a mapped kagent Agent.
The schedule is a five-field cron expression or an interval such as `every 30m`,
with a minimum of one minute. Use `timezone` to select the timezone, which
defaults to UTC. Guild returns the Routine after kagent accepts the schedule.
Send the same `Idempotency-Key` when retrying the same creation request.
Historical one-time Routines stay readable.

```bash
curl -X POST localhost:8080/api/v1/agents/$AGENT/routines \
  -H "authorization: Bearer $TOKEN" -H 'content-type: application/json' \
  -H 'idempotency-key: inbox-digest-example' \
  -d '{"name":"digest","kind":"cron","schedule":"0 9 * * 1-5","prompt":"Digest the inbox."}'
# run it now, and read its runs:
curl -X POST localhost:8080/api/v1/agents/$AGENT/routines/$ROUTINE/run -H "authorization: Bearer $TOKEN"
curl localhost:8080/api/v1/agents/$AGENT/routines/$ROUTINE/runs -H "authorization: Bearer $TOKEN"
curl localhost:8080/api/v1/agents/$AGENT/routines/$ROUTINE/delivery-chat -H "authorization: Bearer $TOKEN"
```

`GET /api/v1/agents/:id/routines/:rid` reads a Routine. The creator can
use `PATCH` to edit a linked schedule or pause it by setting `enabled` to
`false`. A Routine manager can update its Guild `delivery` setting. The creator can
trigger a linked schedule through `POST .../run` and reuse `Idempotency-Key`
for retries. The response includes the Run identified by the native execution
ID and `chat_id: null` while Guild projects the completed execution. `DELETE`
removes the native schedule from the active list and preserves the Routine
and its Run history by ID. Historical unlinked Routines support reading history,
edits to name, prompt and delivery, and deletion. Triggering a historical Routine returns
HTTP 409 `unlinked_schedule`.

## SSO

Set the deployment's OIDC issuer, client ID and client secret as described
in [deployment configuration](deploy-nuances.md#oidc-sign-in). Browser login
starts at `GET /api/v1/auth/oidc/login?org_id=…`. The callback provisions
an OIDC Member on first login and issues a session.

## Attachments

`POST /api/v1/chats/{id}/attachments?filename=…` (raw body) uploads. List and
org-scoped download go through `/api/v1/attachments/{id}`. Bytes live in
object storage.

## Registry integration items

`POST /api/v1/registry/integration/{slug}/install` installs an MCP plugin
bundle (a `manifest.json` with an `mcp` block) as a disabled org integration.
An admin enables it and sets its secrets. A bundle that carries a
`routine.json` is refused.

## Org events

Events are written to the `events` table and fanned out over Postgres
LISTEN/NOTIFY to the member WebSocket as `org_event` frames.
`GET /api/v1/events` returns the latest 200. Emitted on registry
publish/update/unpublish/fork, skill install/uninstall/pin, and member join.

## Queue a message while a Thread is busy

`POST /api/v1/threads/:chatId/turns` accepts the message with
`queued: true` and `status: "pending"` if another kagent Task owns
the Thread. Guild dispatches waiting commands in their accepted order.
Retry a delivery with the same `user_message_id` to receive the command's
current status. The member WebSocket's ThreadState carries the queue.
`DELETE /api/v1/threads/:chatId/pending/:messageId` withdraws a command
while it is waiting. The hosted kagent path does not promote a pending
command to steering.

## Wire types

`protocol/*.schema.json` is the contract. The TypeScript types are
hand-written from it in `packages/wire`, the Rust types in
`crates/protocol/src`. Nothing generates either side.

## Desktop release

`GET /api/v1/updates/latest.json` serves the public Tauri manifest for the
version and source commit embedded in the running server. Guild validates
the exact tag in `GUILD_RELEASE_REPOSITORY` and serves HTTP 204 when it cannot
verify the complete release. The stable or develop channel follows the
deployed version. An explicit query for the other channel returns no release.

The authenticated release listing and download routes expose metadata and
GitHub download URLs for the same deployment.
