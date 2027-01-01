# 005 Live state

This document explains how what the server knows reaches what a person sees. It covers the member socket, frames, push notifications, and URL addresses. It builds on [001 Domain model](001-domain.md) through [004 Capabilities](004-capabilities.md).

## The rule

**The server pushes every fact a person sees change; the client applies it and never re-fetches.**

That covers messages, Turn progress, Run status, the Thread list, the subagent tree, unread state, context occupancy, compaction availability, Machine presence, the Agent list, Profiles, Member Routines, the Skill catalog, the App list, Spaces and document ingestion status, workspace identity, and the Member's profile. An HTTP read may seed the first paint. After that the socket is the only live source: no timers, no interval refetch, no refresh on focus. A new display fact is not done until it has a frame, a push site in the server, and a handler in the client.

Two kinds of data stay as HTTP reads because they are not live state:

- **Windowed analytics:** Usage token aggregates and Activity over a time range, queried from PostgreSQL with an explicit Refresh control.
- **Read-only admin directories:** IdP-synced user and team lists read when opened in Organization settings.

## Concepts

| Concept | Definition | Rules it keeps | Why it exists |
| --- | --- | --- | --- |
| Member socket | A client's one WebSocket to the server (`/api/v1/ws`) | Opened with an HMAC-SHA256 signed single-use connect ticket (30 s TTL, atomically claimed from its issuing replica over Core NATS). At most 128 sockets per Member. Pinged every 15 s and closed after 30 s of silence. Session validity is checked continuously and emits `auth_required` on expiry or revocation | One channel for all live state |
| Frame | One tagged message on a socket | Every tag is declared in `protocol/socket.schema.json` with a fixture. Readers ignore unknown tags and fields | A typed contract across Go, Rust, and TypeScript |
| Sync | The bracket in which a client asks for one Thread (or Activity view) and receives its authoritative view | `sync_begin` … `sync_done`. Holds back deferred frames until the bracket closes | A first view consistent with what follows it |
| Shown Thread | The Thread a socket's latest `sync` named | Thread-view frames go only to sockets showing that Thread | A socket gets only what it displays |
| Read marker | A Member's highest read event of a Thread | Moves only forward while the Thread is open, visible, and focused | Unread state and notification suppression |
| Push subscription | A browser or device registered for Web Push | Removed when the push service reports it gone | Tells a Member a Run ended when no client is watching |

## Frames and where they go

| Scope | Frames |
| --- | --- |
| Sockets showing the Thread | `thread_state`, `thread_events`, `live_frame`, `context_usage` |
| Every socket of the Thread's Member | `chat_status`, `chat_row`, `thread_list`, `archived_thread_list`, `subagent_tree`, `chat_tree`, `project_list`, `machine_list`, `routine_list` |
| The Member's member sockets | `machine_status`, `member_profile`, `member_connections` (required and available Team Integrations, personal OAuth connection status, and the live unconnected/expired badge count for onboarding and the Connections nav item), `mcp_server_clients` (the Member's connected external MCP clients with their OAuth activity) |
| Members who may see the Agent, Profile, App, Space, or Skill | `agent_list`, `profiles`, `skill_catalog`, `app_list` (including each App's per-viewer readiness/missing-connection status), `space_list`, `space_event` (delivered on `work` and `control` surfaces for Space metadata, access, and document ingestion updates across standalone and Project Spaces); `agent_threads` carries visible Threads and `agent_run` reaches the requesting Member |
| Admin sockets (Organization settings) | `admin_profiles`, `admin_integrations`, `admin_llm_config`, `admin_identity` |
| Sockets showing a Conversation in Activity | `activity_conversation` carries the newest durable page to the Thread owner or an Org admin |
| Sockets subscribed to the Activity list | `activity_list` carries the authorized list backed by PostgreSQL totals; `activity_list_unavailable` reports a query failure for retry |
| Members who can read a Task | An ordered Core NATS subscription for Task changes pushes `workspace_sync(task_detail)` to update the timeline and roster. Each viewer’s `channel_tasks` list includes only their unread public comment mentions. The Inbox links each mention to its exact comment. Opening the link marks just that mention read. Peer DMs do not create personal Inbox mentions. |
| Members who may write to a Task | `channel_tasks` carries each open public assignment question with its worker, assignment, comment, text and creation time. The Inbox shows the question even when the Task is in progress. The first authorized answer or assignment settlement removes it from the next snapshot. |
| Members who may read a Run in Activity | `activity_run` carries the Run, durable steps, and counts; `activity_run_unavailable` reports an inaccessible or missing Run |
| Every socket of the Org | `org_event`, `workspace_identity` |
| One socket | `hello`, `pong`, `error`, `sync_begin`, `sync_done`, `auth_required`, `displaced` |
| One Machine | `tool_dispatch`, `tool_cancel`, `machine_request` |

A client sends `sync` (carrying `chat_id`, `run_id`, `activity_chat_id`, or `activity_list`), `read`, and `ping`. A paired Machine also sends `tool_result` and `machine_response`.

### The first view, `thread_state`, and `context_usage`

On connect the server sends `hello`, then the Member's workspace (`thread_list`, `archived_thread_list`, `project_list`, `machine_list`, `routine_list`, `workspace_identity`, `member_profile`, `member_connections` required-account badge state, `mcp_server_clients` connected external MCP clients), followed by `agent_list`, `profiles`, `skill_catalog`, `app_list` (with per-viewer readiness), and `space_list` (on `work` and `control` surfaces). Admin sockets also receive `admin_profiles`, `admin_integrations`, `admin_llm_config`, and `admin_identity`.

The server tracks each catalog provider that has hydrated successfully on a socket. A provider that fails or exceeds its five-second deadline is retried automatically with bounded backoff while the socket is open, and on later syncs after the retry budget is spent. A provider that already succeeded is not resent.

- **`workspace_identity`** carries the workspace name, logo URL, `server_version`, active `remote_images` policy (default `auto`), and `telemetry: true`. Telemetry is always enabled; browser telemetry proxies through `POST /faro/collect` and server Run traces export over OTLP whenever configured.
- To show a Thread, the client sends `sync`. Inside `sync_begin` … `sync_done` the server:
  1. Checks read access.
  2. Sends `chat_tree`, `subagent_tree`, and `context_usage`.
  3. Sends `thread_state`: the newest durable events, `has_more`, unsaved text and thinking of a running Turn, `generating`, `phase` (`starting`, `recalling_memory`, or `working` while generating), `compacting`, `compaction_available` (boolean, `true` when hosted compaction is available), `approval_mode` (the Thread's per-chat tool-approval default, or `default` when the Member's account policy applies), the bound `project`, and the atomic FIFO `queue` (queued inputs with `mode: "queue" | "stop_and_send"`).
- **`context_usage`** carries `tokens` (the active Session's occupied tokens), `context_limit`, `session_id`, and the model reported by the hosted agent loop. Both values are `null` when unreported, and clear immediately on confirmed compaction or Session replacement. The client renders the context meter only when `tokens >= 0` and `context_limit > 0`.

Frames that would race the view are held by the socket sync gate (`DEFERRED_UNTIL_SYNC`) until `sync_done`: `error`, `chat_status`, `live_frame`, `org_event`, `subagent_tree`, `chat_tree`, and `context_usage`. Every other frame (including `space_list` and `space_event`, with `DeferredUntilSync: false`) goes out immediately.

### The durable log and the live stream

Two streams reach a shown Thread:

- `thread_events` carries durable PostgreSQL rows past the client's sequence number (including session restoration notices and confirmed compaction events).
- `live_frame` carries a running Turn's streaming `StreamEvent` deltas (`delta`, `thinking_delta`, `phase`, `idle`, `done`, `error`, `tool_call_delta`, `tool_call_done`, `tool_started`, `tool_completed`, `approval_requested`, `approval_resolved`). It is never stored and is stamped with the current sequence number.
- The worker commits completed steps and tool calls and results as durable Thread events.

Both go through the Thread's ordered chain so a durable row never overtakes its own live frames. A client drops any `thread_state` older than the one it holds.

### From a write to a frame

A write that changes display state publishes a notification on the Core NATS real-time bus (`guild.notify.<channel>`, subscribed via `guild.notify.>`) after committing to PostgreSQL (`guild_thread_committed`, `guild_turn_queue`, `guild_chat_status`, `guild_chat_approval`, `guild_workspace`, `guild_workspace_identity`, `guild_events`, `guild_compaction`, `guild_context_usage`, `guild_projects`, `guild_machines`, `guild_machine_status`, `guild_chats`, `guild_activity_conversation`, `guild_activity_list`, `guild_subagent_tree`, `guild_subagent_runs`, `guild_agents`, `guild_agent_runs`, `guild_routines`, `guild_agent_threads`, `guild_skills`, `guild_apps`, `guild_spaces`, `guild_member_connections`, `guild_mcp_server_clients`, `guild_execution_profiles`, `guild_admin_integrations`, `guild_admin_llm_config`, and `guild_admin_identity`). Usage and Run commits publish `guild.notify.guild_activity_list`. Every `guild-server` replica subscribes to Core NATS (`server/pkg/bus`) and fans notifications out into authorized frames for its connected sockets.

Volatile real-time traffic rides dedicated Core NATS subjects without touching PostgreSQL:

- **Live streaming (`guild.live.<chat_id>` and `guild.live.<chat_id>.snapshot`):** `guild-worker` publishes streaming `StreamEvent` deltas directly to `guild.live.<chat_id>`. Each `guild-server` replica holding sockets viewing that Thread subscribes to `guild.live.<chat_id>`, maintains a local volatile buffer, and fans out `live_frame` messages to authorized sockets. When a client syncs mid-Turn or a replica detects a sequence gap, the server fetches the full accumulated text and thinking prefix on demand via Core NATS Request-Reply (`guild.live.<chat_id>.snapshot`). A snapshot replaces the displayed prefix, and a committed event or live reset clears the corresponding volatile buffer.
- **Turn stop (`guild.stop.<turn_id>`):** Any `guild-server` replica cancels a running Turn by publishing to `guild.stop.<turn_id>`, reaching whichever `guild-worker` replica executes that Turn.
- **Machine presence and RPC (`guild.machine.*`):** Paired-Machine online presence broadcasts across `guild-server` replicas on `guild.machine.presence` and reconciles on `guild.machine.presence.sync`. Tool dispatches, cancellations, machine requests, and displacement notices route across replicas over `guild.machine.<machine_id>.dispatch`, `guild.machine.<machine_id>.cancel`, `guild.machine.<machine_id>.req`, and `guild.machine.<machine_id>.displace`.
- **Connect ticket single-use claim (`guild.ws.ticket.claim.<pod_id>`):** HMAC-SHA256 signed tickets (30 s TTL) embed their issuing replica's pod ID; consuming a ticket claims its JTI atomically on the issuing replica (locally or via fail-closed Core NATS Request-Reply on `guild.ws.ticket.claim.<pod_id>`) so every ticket is accepted at most once across replicas.

Bursts are shaped:

- A changed Thread view republishes after one quiet 100 ms tick (300 ms max) and only when changed.
- Catalog and list pushes coalesce bursts and skip identical frames per socket. A Thread list whose row set and order are unchanged emits single `chat_row` deltas to clients supporting `chat_row`.
- Org-wide connection and admin catalog refreshes run off the notification loop with bounded per-user provider calls, so a slow provider never stalls Thread and chat status pushes.

When the Core NATS connection reconnects, each server replica re-pushes workspace, Agent, App, Space, Routine, and Skill state for every connected Member, re-captures every shown Thread, and reconciles paired-Machine presence across replicas (`guild.machine.presence.sync`).

### Blocked and unread Threads

A Thread's list row shows **Blocked** when an approval or unanswered `ask_user` question on its active hosted Turn requires Member input. The request, recorded response, and Turn settlement re-push the Thread list.

A Thread is unread when it is not generating and has an assistant message past the Member's read marker. Moving the marker re-pushes the Member's Thread lists.

When a Turn ends, the server waits through a short read grace period. If the read marker has not reached the Turn's last event, it sends one Web Push per registered device (at most one per Thread every 20 seconds, keyed by Thread topic). The push names the Thread and outcome, never message content.

The desktop shell delivers native OS notifications, an audio chime, and continuous taskbar/Dock attention pulsing (`request_user_attention`) directly from member-socket updates when a Turn finishes, a routine delivers an unread Thread, or a Turn blocks waiting for approval or user input while the desktop window is unfocused, minimized, or hidden in the tray. Each channel is toggled independently in Settings → Notifications; OS notifications are off by default, while sound and taskbar/Dock pulse are on by default. Focusing the window clears attention, and clicking a native notification restores the window and opens the Thread.

## Machines on the socket

The connector exchanges its credential for a one-use ticket bound to its
Machine ID. The server checks the backing session, organization, registration
owner and ownership scope. This socket carries Machine operations and replies.
The application receives display state over its own member socket.

A paired Machine connects to any `guild-server` replica on `/api/v1/ws` with its machine ID and instance ID. It is online exactly while it holds its cluster-wide singleton slot, coordinated across replicas over Core NATS (`guild.machine.presence`, `guild.machine.presence.sync`, `guild.machine.<machine_id>.displace`):

- A second instance is refused with `displaced`.
- A reconnect of the same instance replaces its stale slot across replicas.
- Only a first claim or release changes presence and pushes `machine_status` across replicas holding the Member's sockets.

Tool dispatches, cancellations, and Skill sync (`skills.sync_v1`) requests route from any replica to the replica holding the Machine's socket over `guild.machine.<machine_id>.{dispatch,cancel,req}`. Skills are pulled over HTTP (`GET /api/v1/skills/sync-payload`) on connect and converged on `skills.sync_v1` `machine_request` frames.

## Addresses

All navigation state is URL state — including standalone Spaces (`/spaces/...`) and Project Space workspaces (`/project/<id>/workspace/...`). The route model (`client/src/views/thread/route.ts`) parses the path into a `ChatRoute` and applies changes as patches through one history writer. A discrete pick pushes an entry; a text filter or normalizing rewrite replaces one. Deep links, reloads, and back/forward navigation always land on the exact view.

## The client

The client keeps server state in stores written only by frames. HTTP seeds fill a store only before a frame arrives; frames always win over seeds. Sign-out resets every store immediately.

The only client-owned state is a pending send and composer drafts. `busy` is derived from `generating` and pending sends. While a Turn is running and no trailing work block owns the indicator, the client renders the server-reported runtime phase: `starting` remains silent for the first 5 seconds and shows `"Waiting for the agent to start"` thereafter; `recalling_memory` shows `"Recalling memory"`; `working` shows `"Agent is working"` with an elapsed timer; `compacting` indicates active compaction. The Work composer submits directly to the Thread's configured Profile (with optional Profile selection when multiple Profiles are available in Work), supports mid-turn **Steer**, displays queued inputs with **Remove** and **Stop and send** actions, enables the compact control strictly from `thread_state.compaction_available`, and displays the context meter strictly when `context_usage` carries valid active-Session occupancy (`tokens >= 0` and `context_limit > 0`).

Guild names an untitled Member Thread from its first nonblank message using `GUILD_TITLE_MODEL_URL` / `GUILD_TITLE_MODEL` when configured (or derives a short label from the first message otherwise) and pushes the title over the member WebSocket. Manually renamed Threads keep their title.

On every reconnect the client clears its watermarks and syncs again. When it wakes or becomes visible, it checks the socket and syncs without HTTP polling.

## Rejected

| Rejected | Reason |
| --- | --- |
| Polling, interval refetch, refresh on focus | State drifts between polls and obscures hung clients |
| A second stream for Thread updates (SSE) | Two transports drift; the member WebSocket is the single push path |
| Re-sending the whole workspace on every change | Per-socket diffs and `chat_row` deltas keep traffic minimal |
| Sending every Thread's view to every socket | Only sockets showing a Thread receive its event and live streams |
| Push content in Web Push notifications | A push is a hint; message content stays on the server until sync |
| Disabling telemetry from a client/admin toggle | Telemetry is always enabled; payload and email capture are controlled by deployment configuration |
