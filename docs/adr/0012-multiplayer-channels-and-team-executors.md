---
status: proposed
---

# Multiplayer channels and non-personal team executors

Guild is designed around one-member conversations: every Thread belongs to one
Member, every Run acts for that Member, and every paired Machine belongs to
that Member. This ADR defines how to add Slack-style **multi-agent,
multi-human multiplayer work** to Guild while keeping its core guarantees:
zero credential lending, server-as-source-of-truth live state, durable
execution, and a minimal domain model.

## 1. Symmetric model: Personal vs. Team multiplayer

Guild keeps personal work and multiplayer team work strictly symmetric using
the same underlying primitives (Teams, Access lists, Shared Connections,
Spaces, Machines, and Restate Turns):

| Dimension | Personal work (1:1 Thread) | Team multiplayer work (Channel) |
| --- | --- | --- |
| **Conversation** | Private Member Thread (`chats`) | Shared Channel (`channels`) + multiplayer reply Threads |
| **Credentials** | Member's personal OAuth + allowed Shared Connections | Team's autonomous Shared Connections (least-privilege floor) |
| **Executor** | Substrate sandbox + Member's personal paired Machine | Substrate sandbox + Team's non-personal Executor (shared runner / pool) |
| **Knowledge (RAG)** | Any Space the Member can read | Spaces readable by the Channel's team/org or explicitly linked to the Channel |

The boundary flows one safe direction only: a Member of a Team may use that
Team's non-personal Executor from their private 1:1 Thread, while a Member's
personal Machine, personal OAuth credentials, and private Spaces never cross
into a shared Channel.

## 2. Two primitives: Channels and unified Threads

To avoid overlapping concepts (separate AI chats, DMs, channels, and reply
threads), Guild keeps only **two** conversation primitives:

1. **Thread (`chats`):** One focused conversation with 1 to *N* human
   participants and agents.
   - **Solo Thread** (one Member + agent): today's private chat.
   - **DM / Group Thread** (two or more Members, with or without `@agent`): the
     same Thread primitive with multiple human participants—no separate DM
     model.
   - **Channel Reply Thread** (`channel_id` + `root_message_id`): the same
     Thread primitive branched off a Channel message, inheriting that Channel's
     participants, team credentials, and team executor.
2. **Channel (`channels`):** A persistent, never-ending room owned by a Team or
   Access list (`org`, `team`, `user` with `read` or `edit`/post) for ongoing
   updates, human discussion, Routine deliveries, and branching work into
   Threads. There is no separate public/private class: the Access list is the
   whole rule.

- **Optional Project link:** A Channel may link to a Project, bringing that
  Project's standing instructions and linked Spaces (subject to Channel ACLs)
  into agent context.
- **Optional Channel Memory Space:** A Channel may link a dedicated Space whose
  Markdown documents store persistent decisions, conventions, and tribal
  knowledge distilled from channel activity. When `agent_writable` is enabled,
  agents maintain this memory durably with full version history.
- **Per-member read state:** `channel_read_markers(channel_id, member_id, last_read_seq)`
  and `channel_mentions` track unread state and `@mention` notifications per
  Member.
- **Isolated `ChatSession`s:** Each reply Thread binds 1:1 to its own Restate
  `ChatSession` and `TurnWorkflow`, so multiple `@agent` discussions run in
  parallel inside one Channel while retaining FIFO queue, mid-turn Steer, Stop,
  compaction, and durable recovery.
- **Speaker attribution & multiplayer steering:** Messages passed to the model
  are explicitly speaker-attributed (`[Alice]: ...`, `[Bob]: ...`,
  `[Profile]: ...`). Any authorized participant can steer an active Thread,
  answer an `ask_user` question, or settle a pending tool approval (first
  decision wins, recorded in PostgreSQL with actor attribution).
- **Promoting solo Threads:** Adding a teammate to a solo Thread—or promoting
  it into a Channel—reuses the same Thread object. The owner explicitly
  confirms history visibility for the newly added participants, and from that
  point forward the Thread drops personal OAuth and personal Machine access in
  favor of the shared boundary.

## 3. Access and credentials (least-privilege floor)

Shared channels reuse Guild Gateway's existing **Shared Connections** and
non-human (`bot`) Actor rules ([002 Access](../domain/002-access.md))—no
separate bot credential store is introduced.

- Every Shared Connection already carries `audience_mode` (`org`, `teams`,
  `admins`), `allowed_teams`, an optional `tool_ceiling` (`read`, `write`,
  `admin`), per-tool overrides, and **"Allow autonomous agents"** (off by
  default).
- Admins enable **Allow autonomous agents** on existing team Shared
  Connections—or add a narrower Shared Connection (e.g., read-only) on the same
  Integration—to define the exact tool ceiling for channel agents.
- Channel agents **never** receive `admins`-only connections, **never** receive
  any Member's personal OAuth tokens, and **never** reach any Member's personal
  paired Machine, even when an Org admin invokes them.

### Mapping Channels to Teams

1. **Team Channel (`team: engineering`):** Bots inherit
   `teams = ["engineering"]` and receive `org` + `engineering` autonomous
   Shared Connections.
2. **Org-wide Channel (`org`):** Bots inherit no team grants and receive only
   `org`-wide autonomous Shared Connections.
3. **Cross-functional or ad-hoc Channel (multiple teams or individual users):**
   The safe default is **intersection**—only `org`-wide autonomous connections
   plus Spaces explicitly linked to the Channel—so one team's credentials never
   leak to another. If a cross-functional room genuinely requires a specific
   Shared Connection or Profile, an admin explicitly attaches it to that
   Channel.
4. **Optional gated human attribution:** When an action requires personal
   segregation of duties (for example, opening a pull request under the
   invoking engineer's account), the agent completes all research and build
   work under the shared service bundle and requests explicit human approval
   for that single attributed handoff.

## 4. Non-personal Team Executors (Shared Machines / Runners)

Engineering teams working in multiplayer Channels need real servers—VPC
devboxes, monorepo build hosts, GPU machines, or macOS build nodes—connected as
Guild executors.

Guild generalizes `Machine` (`owner_kind: member | org`) over the existing
outbound `/api/v1/ws` machine socket, Core NATS routing (`guild.machine.*`),
`machine_roots`, and `exec_policy`:

- **Outbound enrollment:** A headless runner (`guild-runner`) enrolls with an
  admin-issued token from Control Center and dials out over WebSocket to
  `guild-server`, requiring no inbound firewall ports.
- **Team assignment:** Assigned to `org` or `allowed_teams` in Control Center
  with explicit `machine_roots` and an **"Allow in Channels / Autonomous"**
  toggle.
- **Workspace isolation (`machine_roots` mode):**
  - `shared`: direct access for read-only inspection, logs, or ops tooling.
  - `worktree`: on a Thread's first tool call, the runner provisions an
    isolated `git worktree` (sharing the host's `.git` objects and build
    caches), pins the Thread to that worktree, and cleans it up on archive or
    idle expiry so concurrent agents never clobber each other.
- **Pools and Thread pinning:** Runners register under a named pool (e.g.,
  `eng-linux`, `gpu-a100`) and advertise `max_concurrent_runs`. A new Thread
  binds to an online runner in the pool with a free slot and remains pinned to
  that runner for its lifetime; if the runner goes offline, tool calls fail
  explicitly (`machine offline`).
- **Per-Machine / per-Pool exec policy:** Extends static exec rules per runner
  pool (allowlisting safe build/test commands while gating or forbidding
  destructive or deployment commands). Unattended Routines on a shared runner
  execute allowlisted commands only.
- **OS containment:** `guild-runner` runs as a dedicated unprivileged OS user
  restricted to its configured `machine_roots`. Guild Gateway secrets never
  leave Gateway.

## 5. Multi-agent coordination and Routines

- **Context partitioning over noisy bot chatter:** Default multi-agent work
  uses Guild's native Subagents (a primary coordinator Profile delegating to
  narrow specialist subagents in isolated context windows and verifying outputs
  in the sandbox/runner before replying) rather than multiple bots conversing
  publicly in the main channel.
- **Bot-to-bot loop guards:** When multiple Profiles are active in a Channel
  (or when ambient channel participation is enabled on a designated channel),
  Guild enforces explicit handoff rules and hard bot-to-bot turn caps to
  prevent infinite reply loops.
- **Routines to Channels:** Extend `agent_routines.delivery_chat_id` so a
  Routine can deliver directly into a Channel where teammates and agents can
  triage in-thread.

## 6. Live state and wire contract

All Channel state follows Guild's push-only contract
([005 Live state](../domain/005-live-state.md)):

- **Contract frames** (declared in `protocol/socket.schema.json` with fixtures
  in `protocol/fixtures/socket.ServerFrame.json`, mirrored in `packages/wire`,
  `client/crates/protocol`, and `server/pkg/hub/`):
  - Workspace scope: `channel_list`, `channel_row`.
  - Shown Channel / reply Thread scope (inside `sync_begin` ... `sync_done`
    when `sync` names `channel_id` / `root_message_id`): `channel_state`,
    `channel_messages`, `channel_thread_state`.
  - Volatile frames: `channel_typing` and `member_presence`.
  - Streaming agent replies reuse `live_frame` (`guild.live.<chat_id>` and
    `.snapshot`).
- **Core NATS subjects:** `guild.notify.guild_channels` and
  `guild.notify.guild_channel_messages` for committed updates;
  `guild.live.channel.<id>` for typing/streaming; `guild.presence.<org_id>`
  for Member online presence across replicas.
- **Notifications:** Web Push and desktop notifications trigger on DMs,
  `@mentions`, and replies to participated threads after the existing
  read-marker grace period.

## 7. Work and Control Center UI

All Channel and Team Executor views follow [Guild UI principles](../work-ui.md)
(no badges or pill tags anywhere, Hugeicons at `1.85` stroke weight, `FadeText`
trailing fade instead of ellipsis, no focus outlines on inputs, 44 px shared
toolbar row, and URL-driven navigation):

- **Routes:** `/channels/<id>` and `/channels/<id>/t/<msg_id>` (right-hand
  reply Thread drawer, full-pane on narrow viewports); solo and DM/group
  Threads share the existing `/chat/<id>` route.
- **Sidebar:** Two conversation groups inside the single vertical scroller:
  **Channels** (persistent team rooms) and **Chats** (a unified recency list of
  solo agent Threads and human DMs/group Threads, filterable via `All`,
  `People`, and `Agents` in the section filter arrow). Unread items use bold
  names and plain muted mention counts; Member presence uses subtle online dots.
- **Strict UI minimalism:** Operational plumbing labels (credential boundaries,
  runner pool names, worktree paths, multiplayer participant footers) never
  appear in composers, headers, or message chrome. They live strictly inside
  the header chevron menu and Control Center.
- **Three connected surfaces:**
  1. **Channel stream:** Grouped human/agent messages with plain muted role
     metadata (`Routine · 09:00`, never `BOT` pills), inline collapsible tool
     cards, `openui` blocks, and reply summaries (`3 replies · Blocked · 1m`).
  2. **Attention inbox:** Surfaces only active Threads and Channels requiring
     human approval, clarifying answers, or mention responses so parallel agent
     runs stay quiet.
  3. **Side-by-side artifacts:** Linked Space Markdown documents and Guild Apps
     open alongside the conversation as living deliverables.
- **Header:** Top bar uses `Channels / #name` with a single down-chevron menu
  holding topic, Access list, linked Project/Spaces, bound runner pool,
  notifications, and archive/delete.
- **Global Search (`Cmd+K`):** Extends federated `GET /api/v1/search` with a
  `Channels` tab that jumps directly to `/channels/<id>?seq=<n>`.
- **Control Center:** Adds management for Shared Machines / Runner pools,
  enrollment tokens, `allowed_teams`, `machine_roots` (`shared` vs.
  `worktree`), per-pool exec policies, and live online/slot status.
