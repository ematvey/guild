# 003 Execution

Guild admits Member requests, headless Runs, Routine occurrences, and Space
document ingestion through `guild-server`. Restate runs the hosted agent loop
and durable Space ingestion workflows on `guild-worker`.
PostgreSQL holds the durable transcript and the queryable records for Turns,
Runs, usage, approvals, subagents, Routine history, and indexed Space chunks.

## Profiles and execution authority

Control Center manages organization Profiles and designates separate defaults
for Threads and Routines. A Profile sets the model route, system prompt, MCP
tool policy, egress profile, subagent policy, allowed teams,
and availability in Work. An empty model route inherits the organization's
default Gateway route. Guild checks Profile access against the Member's or
workload's current roles at admission. The installation selects a single
sandbox image through `GUILD_SANDBOX_IMAGE`.

The worker calls Guild Gateway directly on `/v1/*` and `/mcp` with signed HMAC
caller headers and `X-Guild-Run-Id`. Gateway resolves model routes and eligible
connections under the caller's identity and attributes usage to the issuing
Run. The agent loop evaluates Profile tool selection and approval
requirements for Gateway, personal, Guild, and paired-Machine MCP Tools.
Gateway authorizes connection and tool access. The worker discovers and calls
custom personal MCP servers through Guild Server for interactive human Turns.
The approval judge uses the Org’s saved policy prompt when configured.
Sandbox file and shell Tools, interactive questions, and subagent controls
run outside the MCP policy.

## Turn admission and durable execution

`POST /api/v1/threads/:id/turns` checks Thread and Profile access and records a
`TurnCommand` in PostgreSQL under the message ID. Retrying with the same ID and
request returns the existing admission. Reusing the ID with different
material fails. The Headless Runs API uses the same execution model and
exposes Run state and events through HTTP and SSE.

- **`ChatSession`** is a Virtual Object keyed by Thread. It serializes admission,
  the FIFO queue, steering, and settlement. One Turn runs per Thread. Members
  can remove pending inputs or prioritize one with Stop and Send.
- **`TurnWorkflow`** is keyed by Turn and runs the multi-step model and tool
  loop. Restate journals completed work so the invocation resumes across
  process restarts. Model and tool operations run outside the Thread's
  exclusive Virtual Object handlers. Turns have no default model step limit,
  no command-length cap on `machine_exec`, and no hard `stuck_loop` abort:
  tool validation errors, execution failures, and approval-judge refusals (with
  the judge's reason) are always delivered back to the model as `is_error: true`
  tool results so the run completes if at all possible. Background/unattended
  runs skip the LLM approval judge and rely on static exec policy and explicit
  `deny`/`never` rules.
- **`CompactWorkflow`** runs manual compaction. The agent loop also compacts
  proactively before a model step when reported usage or the current
  message estimate reaches 80% of the context limit. It also retries after
  compaction on model context overflow. Compaction first prunes oversized
  tool results to a head and tail while keeping any workspace output path,
  then writes an eight-section structured
  checkpoint and keeps about 16% of the window as a verbatim tail. When the
  exact request fits, the summarization request replays the last request's
  system prompt, tool schemas, and shadowed messages, then appends the
  compaction instruction as the final user message so the provider prefix
  cache is reused. When that request cannot fit the context window, compaction
  segments the prefix into bounded summarization calls, merges the partial
  checkpoints, and reduces oversized checkpoints with bounded summarization
  instead of clipping them. Successful
  compaction records a durable anchor in `thread_events` and updates the
  active model context.

`ChatSession` keeps active model context in Restate K/V, including attachment
references to S3. PostgreSQL holds committed messages and tool
events. A cold session hydrates model context from the transcript and its
compaction anchor. Idle Thread state evicts after 24 hours by default,
guarded by the session activity sequence. Workflow completion, idempotency,
and journal retention are one hour for the corresponding runtime services.
A successful user Turn can name an untitled Thread from its first message.
A manually set title takes precedence.

## Steering, Stop, and human decisions

Steering adds guidance to the active Turn at a safe step boundary.
`CommitTurnResult` atomically checks for pending steers before settling a Turn.
If a steer arrived while the final answer was being prepared, the workflow
continues with that guidance before it advances the queue.

Stop signals the active workflow and asks the worker to interrupt live work,
so the Turn can settle with its partial text. After a grace period, Restate
cancels an invocation that still runs. Cancellation cascades to active
children, and fallback settlement advances the queue only after the targeted
Turn is terminal.

Interactive approvals and questions suspend the workflow on durable
promises. A waiting Turn holds neither compute nor the `ChatSession` lock.
A single Go connector serves personal and Team Machines. Each registration
has its own service, Machine credential, execution process and update state.
The desktop manages personal enrollment through local IPC. Closing the desktop
leaves execution available. Signing out detaches the personal registration.
A Team enrollment code creates an organization-owned Machine with the issuing
administrator's selected pool, Team access and Channel policy. The code cannot
create a member login. Both personal Machines and Team Machines discover
installed external CLI/ACP harnesses and models, attach Guild MCP tools on
harness turns, and supervise external harness execution; isolated Git worktree
harness dispatch requires a Team Machine with configured worktree roots, and
personal Machines accept runs only for their owning Member and personal
Swarms. Registrations running as the same OS account share its filesystem
rights. Use separate OS accounts for distinct trust boundaries.

Approval mode and exact-call receipts govern tool dispatch. Paired-Machine
`machine_exec` passes the static exec policy (`server/assets/exec_policy_base.rules`).
A Member configures approved local root folders (`machine_roots`) on their
own paired Machines so any Turn owned by that Member dynamically discovers
online Machines and operates inside those folders via `machine_list`,
`machine_read`, `machine_write`, `machine_edit`, and `machine_exec` without
requiring a Project binding; other Members never see or access
another Member's Machines even inside a Shared Project. A Project local folder
link is display state for the owner and does not constrain which approved
roots that Member's Turns may use. Unattended runs deny
calls that still require a human decision.

## Substrate sandboxes

The worker provisions an isolated Substrate Actor on the first sandbox tool
call. Model-only turns need no Actor. `guild-sandboxd` serves
`SandboxService` gRPC over `atenet-router` using the worker's projected
Substrate identity. Sandbox egress is denied by default. Profile egress
policy can allow approved destinations through HTTPS inspection or TLS
passthrough. HTTPS inspection mounts the trust bundle in the Actor.
A changed egress policy gets a new Actor.

Sandbox files and the `Exec` idempotency records live on the Actor's
`/data` volume. Repeated calls with the same idempotency key reuse recorded
results. An interrupted operation with an indeterminate result fails closed.
`ChatSession` schedules a delayed idle-suspension check whenever sandbox
activity changes. An active or recently used sandbox stays running, and the
worker resumes a suspended Actor on demand.

## Native subagents

A Profile can enable synchronous and asynchronous child Turns. Guild reserves
subagent slots against depth, concurrency, and per-Turn limits. A child runs
in its own Thread with inherited authority narrowed by the parent policy,
and gets its own sandbox if it needs one. A Profile override requires the
parent Profile’s permission and the caller’s current roles. A parent Turn
can steer or stop children that belong to its Thread.

A synchronous child returns its result to the suspended parent workflow.
When the Profile allows a synchronous child to ask for approval, the request
appears in the interactive ancestor Thread and the Member’s decision resumes
the child Turn. Asynchronous children run unattended and can finish after
the parent settles, then enqueue a result Turn for that parent Thread.
Restate enforces the Profile’s execution deadline for both modes. Child Runs
and their status appear in the subagent tree.

Default subagent listings and `subagent_tree` projections keep all active
(`spawning`, `running`, `waiting_approval`) children (and their ancestor chain)
plus the 10 most recently completed children, along with `total_children` and
`hidden_completed_count`. Older completed runs remain persisted and inspectable
on demand via `GET /api/v1/threads/:id/subagents` with pagination (`limit`,
`offset`) or `include_all=1`.

## Swarm conversations

Direct Team swarms, Personal swarms, and Task-assigned swarms run on one
unified runtime backed by `swarm_instances`, `swarm_peers`, `swarm_posts`, and
`swarm_files`. A Swarm instance (`swarm_instances`) is the primary
self-contained entity: it owns its display label, shared instructions, machine
pool, and each participant’s isolated Profile (`profiles.swarm_instance_id`),
while a Swarm template (`agent_swarms`) is a reusable blueprint. Any active
Member can launch ad-hoc Personal swarms directly (`POST /api/v1/swarm-instances`,
with `swarm_id = NULL`) or create, edit, delete, and launch Personal templates
(`owner_user_id = caller`) using their own connected personal Machines; Org
admins manage Team swarm templates, and Team members can launch direct or
ad-hoc Team swarms with a message and an optional Task link. Deleting a
template sets `swarm_instances.swarm_id = NULL` and leaves running and
historical swarms intact. Assigning a Team swarm to a Task allocates an
assigned Swarm instance and links `channel_tasks.swarm_instance_id` and
`swarm_instances.task_id`; Personal swarms cannot be assigned to shared Tasks.
Linking a Task and assigning a Swarm remain distinct in access and ownership: a
Personal swarm’s access stays private to its owner, a direct Team swarm’s
access follows its Team, an assigned Swarm’s access follows its Task, and
ending a direct conversation leaves any linked Task unchanged.

Interactive Member chats also expose MCP tools for managing Swarm templates and
live instances (`list_swarms`, `swarm_get`, `swarm_create`, `swarm_update`,
`swarm_delete`, `swarm_start` from a template or ad-hoc, `swarm_instance_get`,
`swarm_instance_update`, `swarm_instance_add_peer`,
`swarm_instance_update_peer`, `swarm_instance_save_template`,
`swarm_instance_message`, `swarm_instance_control`) alongside `list_machines`
(covering both personal and Team Machines and their discovered harnesses).
Returned clickable Guild paths (`/agents/swarm:<id>`,
`/agents/swarm:run:<instance_id>`, `/thread/<chat_id>`, `/task/<id>`,
`/boards/<id>`, `/channels/<id>`, `/spaces/<id>/doc/<doc_id>`, `/project/<id>`)
render as inline entity links with SPA navigation across personal chats,
channels, and swarm conversations.

On launch from a template, Guild snapshots the template’s label, shared
instructions, and machine pool onto `swarm_instances` and clones each
participant’s Profile into `profiles.swarm_instance_id` so the running swarm is
completely decoupled from its source template. Each participant receives a
separate internal Thread and an instance-local handle derived from its role
slug (stripping any shared swarm prefix, starting at `<role>-1`). Both direct
and Task-assigned runs support live editing of swarm settings (label,
instructions, machine pool), live editing of individual peer configurations
(handle, display name, role summary, system prompt, model route, runtime,
external harness, machine pool, MCP policy, and brief — reloaded from
PostgreSQL on the peer’s next Turn), whole-swarm pause/resume, per-peer
pause/resume, live participant addition (from an accessible Profile or a pure
inline custom peer spec), live peer retirement (`status = 'done'`, excluding
retired peers from broadcasts and automatic dispatch while keeping their
history inspectable and allowing explicit `status = 'idle'` re-activation), and
saving any live swarm snapshot back into a reusable template. Messages arriving
while a peer is working deliver at the next durable steering boundary or remain
pending until the peer settles.

Participants interact with their active Swarm through one instance-bound MCP
toolset (`swarm_post`, `swarm_read`, `swarm_roster`, `swarm_add_peer`,
`swarm_memory`, `swarm_channel`) scoped automatically by the caller’s
authenticated `swarm_instance_id` without requiring a `task_id`. `swarm_add_peer`
accepts an existing `profile_slug`/`profile_id` or an inline custom peer spec.
For `swarm_post`, the sender can mention `@handles` in the body, pass explicit
`recipients`, set `broadcast=true`, or pass `to_handle` for a private DM. All
public room posts remain visible in every participant’s room history; addressing
controls wakeup routing rather than hiding room messages. Human messages use
`@handle` mentions outside code to address specific peers, or address the active
team when unaddressed. Each participant receives shared conversation guidance
and decides whether the human is addressing them: a normal final answer reaches
the conversation, an exact `NO_REPLY` stays silent, and private peer DMs stay
out of the shared conversation.

Swarm peers are never permanently deleted; instead, `swarm_roster`, HTTP/socket
snapshots, prompt context, and the UI apply bounded query pagination. By
default, listings surface all active/attention peers (`working`, `paused`,
`failed`) plus the 12 most recently active `idle` peers (configurable via
`limit` and `include_dormant`), along with `total_peers` and `dormant_count`.
Older idle peers age out of default prompt summaries and collapse in the UI
behind an expansion control, while their Threads remain inspectable and
addressing any `@handle` wakes that peer.

`SwarmMonitor` reconciles working peers across both direct and Task-assigned
instances without imposing wall-clock turn deadlines: it probes external-harness
processes via Team Machine telemetry, probes hosted peers against active
`turn_commands`, and emits a single non-destructive advisory message when two
peers alternate in the room without a shared memory commit or human input.

## Swarm channels

A direct start and a Task assignment both allocate a Swarm instance. A Task link
does not transfer ownership. Guild retires an assigned instance on reassignment
or Task deletion. Deleting an instance removes its channels and enqueues its Git
archive for deletion.

Participants use `swarm_channel` to publish to flat named channels without waking peers.
All participants can discover, read and search these posts. Each Thread has its
own read position per channel. Reading advances that position. Search leaves it
unchanged. Subscriptions add unread counts to the next Turn without injecting the
bodies. Directed requests and private messages remain in the main conversation
and their existing audiences apply.

## Shared swarm memory

An active participant uses `swarm_memory` to publish, list or read text files
during a Turn. Guild binds the internal Thread to its participant before
admission. The authenticated Thread, Profile and current roster select the
repository. Each direct instance and each Task assignment has its own repository
in `memory_repos` (`scope = 'swarm'`), sharing the same Git-backed object-storage
engine and lock-free optimistic CAS as Profile memory (`scope = 'profile'`).
A Task link does not combine repositories. Private Profile memory stays separate.
Run viewers see the shared file index, flat channels, and live participant state
over the member socket. Reading a file revision requires access to the assigned
Task or membership in the direct instance Team. Both task-assigned and direct
swarm participants report their live status, profile label, Thread ID, turn
count, active turn start time, last activity time, halt reason when paused,
stopped or failed, and active focus when present. The run workspace displays
this live team posture in the right-side inspector alongside files, channels, and
any linked Task so the conversation stream retains full vertical space. On a
Task card or drawer, an assigned Swarm appears as one opaque actor with
aggregate status and an action to open the Swarm workspace rather than exposing
internal participants inline. Activity combines shared exchanges, file updates,
channels and Task events. Directed exchanges fold together. Large messages fold by
omitting the middle while keeping the opening context and closing outcome
visible. Unread mentions and unanswered human-addressed replies appear
separately. Chat retains individual posts. The inspector reads revisions from
the instance repository. Citations include the file path and revision.

Each publication commits to the shared Git branch. Participants share a path and
commit ID in conversation. Reads can select that exact revision. To update a
file, supply the blob ID from its last read. A stale write returns a conflict so
the participant can read and reconcile. Edits to different files preserve each
other. Guild performs object-storage reads, Git commits, and bundle uploads
outside PostgreSQL transactions and commits head updates via optimistic CAS on
`memory_repos.version`, retiring replaced bundles to archive garbage collection.

## Supervision and Task integration

A Thread has one ownership kind. Personal Chats contains user roots. A Profile,
Routine, native Subagent, or Swarm (`owner_kind = 'swarm'`) owns its execution
Threads. The supervisor of a native child is its parent Thread. Swarm
participants are persistent peers; peer messages carry information and grant no
control rights. A participant can use native Subagents for temporary work within
its authority, and a child does not join the swarm roster.

A Swarm template owns its blueprint member Profiles (`profiles.swarm_id`), and
each running Swarm instance owns its isolated participant Profiles
(`profiles.swarm_instance_id`). A Profile belongs to at most one owner (global,
one template, or one instance) and private Swarm Profiles never appear in
standalone Work listings, default Thread/Routine resolution, or background
memory dreaming. Adding a copy of a standalone Profile copies its configuration
and leaves its memory and conversations separate. Each participant uses a
session scoped to that swarm run. Only standalone agents offer a persistent
session across requests. Swarm execution has no turn budget.

Active swarms lists accessible direct and task-assigned conversations, including
those waiting for messages. Each entry opens the unified conversation, live
roster, shared files, and `#channels` workspace; any linked Task opens separately.

When a Swarm instance is linked or assigned to a Task, Guild injects the Task
summary (key, title, brief, and card-writing rights) into the peer’s prompt
context. All Task card mutations (status changes, updates, card comments) go
strictly through the existing narrow Task MCP tools governed by the caller’s
normal permissions. Swarm coordination lives in the swarm conversation rather
than on the Task card, while one thin hook wakes a Task’s assigned
`swarm_instance_id` when a human comments on that Task (addressing `@mentioned`
peers or the active team) regardless of Task status. Task status describes the
outcome and does not retire the roster; explicit pause, end, reassignment, and
deletion control execution.

A Task can go directly to an individual Profile or to a Swarm (which has at
least two configured instances). A Task keeps a single chronological timeline of
comments and events, including human comments, explicit agent card updates,
assignment changes, and status changes. An administrator can review and edit a
public reply before saving it as a shared topic note; only the approved text
enters Profile memory.

After a server restart, the Swarm monitor reconciles a hosted peer only when the
latest run for the same chat, profile, and user started after the peer claimed
its Turn and finished successfully. The Turn number guards against a concurrent
resume. Pending wakeups dispatch cleanly without leaking private swarm messages
onto the Task board.

## Routines

A Routine stores its owner, schedule, timezone, prompt, optional Profile
override, paused state, and delivery Thread in PostgreSQL.
`RoutineScheduler` is a Virtual Object keyed by Routine. Restate delayed
sends drive cron ticks, and a generation check invalidates ticks from an
edited, paused, or deleted schedule. Run Now uses the same dispatch path.

`RoutineRunWorkflow` tracks one occurrence, checks execution authority, and
runs the prompt in an internal child Thread. Settlement records the outcome
and delivers the result to the configured Thread. Three consecutive failed
scheduled runs pause the Routine. The occurrence and execution deadline
survive process restarts.

## Memory and files

The agent loop starts from the Profile’s `system_prompt` (default Profiles seed
a concise, user-facing assistant prompt editable in Control Center, and empty
`system_prompt` values fall back to it). The system prompt holds only stable
text: the Profile prompt, OpenUI guidance when App tools are enabled, static
pull-only conversation history guidance when history tools are enabled, sandbox
guidance, guidance for the visible tool families, and trailing
platform-hygiene guidance. The Member’s installed Skill catalog and matching
Skill instructions, the visible Space catalog, the bound Project’s standing
instructions, paired Machines and approved folders, deferred tool groups, and routine execution facts
are appended as durable `context_message` events when their content changes. Each context message is a
user-role block with a source and digest. A source that becomes empty appends a
clearing block so an earlier block does not stay active. This keeps the system
prompt stable and lets a cold session reproduce the same model history. When a Thread is
bound to a Project, its Turns highlight the Project's linked
Spaces (`project_spaces`, filtered by the caller's Space Access lists) alongside all other
permitted Spaces in Space search and tools
(`spaces_list`, `spaces_search`, `space_list_documents`,
`space_read_document`, `space_create_document`, `space_update_document`,
`space_create`, `project_link_space`, `project_link_local_folder`). Past-conversation recall is pull-only through PostgreSQL-backed
`guild-tools` (`recent_threads`, `thread_search` over indexed multilingual
full-text search on message text and Thread titles, and `thread_history` with
backward, forward, and centered sequence pagination), and is disabled uniformly
when a Profile disables Guild history tools. Thread attachments and uploaded
artifacts live in S3-compatible storage under Thread authorization. The worker
copies Thread attachments into the sandbox workspace with `stage_attachment`
and exports generated workspace files as downloadable
Thread attachments with `upload_file`. Oversized tool results keep a head and
a tail and save the full output to `.guild/tool-outputs/<id>.txt` in the
persistent sandbox `/data` workspace. The truncation notice names that file
and tells the model to inspect it with `exec` and shell tools such as `grep`,
`sed`, `head`, and `tail`. Tool results and errors use short text made for
the model, and the loop adds an advisory context message when the same tool
call repeats three, five, or eight times. Each attachment may contain up to 64 MiB.
Local project folders stay on their owner's paired Machine; the Project keeps only the link to the approved root.

### External harness permissions

The agy adapter labels shell execution and MCP calls as execute requests.
Guild recognizes a structured Guild orchestration call by its server, registered
tool, matching title and argument object. These calls follow the MCP permission
path. Unknown execute requests without a parseable command fail closed.
An empty final response in a channel or task comment carries no claim of success.

A cancelled participant Turn records a failure only when its claim transitions to failed.
Pause and retirement retain their committed status and do not emit a task failure.
