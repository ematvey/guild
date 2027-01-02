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
create a member login. External harness supervision requires a Team Machine.
Registrations running as the same OS account share its filesystem rights.
Use separate OS accounts for distinct trust boundaries.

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

## Direct swarm conversations

A Team member can start a Swarm with a message and an optional Task link. The instance snapshots the roster, instructions and machine pool. Each participant receives a separate internal Thread and an instance-local handle. Human messages address the team or named peers. Guild records the audience of each new post when it is sent. An agent reply enters the shared conversation and explicit mentions wake peers. Addressed posts enter only the named peers’ incoming context. A later roster addition receives the opening brief and shared history without other peers’ targeted exchanges. Messages arriving during a Turn remain pending until the participant is idle. A Team member can end an idle conversation. Ending it leaves the linked Task unchanged.

Shared Swarm posts show the addressed peers or Everyone. For task_swarm_post the sender chooses recipients, broadcast=true, or a private to_handle. Guild resolves recipients to task member IDs. Targeted posts appear in the human conversation and only enter the sender’s and named peers’ agent histories. Body mentions do not change this audience. Human steering and direct-start conversations use @mentions outside code to address peers. Plain names leave the audience unchanged. Each participant receives shared conversation guidance and decides whether the human is addressing them. A normal final answer reaches the human. An exact NO_REPLY stays silent. Private peer messages stay out of the shared conversation. Participants keep updates brief and share detailed evidence by reference.

## Swarm channels

A direct start and a Task assignment both allocate a Swarm instance. A Task link does not transfer ownership. Guild retires an assigned instance on reassignment or Task deletion. Deleting an instance removes its channels and enqueues its Git archive for deletion.

Participants use `swarm_channel` to publish to named topics without waking peers. All participants can discover, read and search these posts. Each Thread has its own read position per topic. Reading advances that position. Search leaves it unchanged. Subscriptions add unread counts to the next Turn without injecting the bodies. Directed requests and private messages remain in the main conversation and their existing audiences apply.

## Shared swarm files

An active participant uses `swarm_files` to publish, list or read text files during a Turn. Guild binds the internal Thread to its participant before admission. The authenticated Thread, Profile and current roster select the repository. Each direct instance and each Task assignment has its own repository. A Task link does not combine repositories. Private Profile memory stays separate.
Run viewers see the shared file index, named topics, and live participant state over the member socket. Reading a file revision requires access to the assigned Task or membership in the direct instance Team. Both task-assigned and direct swarm participants report their live status, turn count, active turn start time, halt reason when paused, stopped or failed, and active claimed work focus when present. The run workspace surfaces this live posture above the stream alongside each peer’s latest shared update and published file. Activity combines shared exchanges, file updates, topics and Task events. Directed exchanges fold together. Large messages fold by omitting the middle while keeping the opening context and closing outcome visible. Unread mentions and unanswered human-addressed replies appear separately. Chat retains individual posts. The inspector reads revisions from the instance repository. Citations include the file path and revision.

Each publication commits to the shared Git branch. Participants share a path and commit ID in conversation. Reads can select that exact revision. To update a file, supply the blob ID from its last read. A stale write returns a conflict so the participant can read and reconcile. Edits to different files preserve each other. Guild stores the compressed repository in object storage and serializes changes to its head in PostgreSQL.

## Supervision and assignments

A Thread has one ownership kind. Personal Chats contains user roots. A Profile,
Routine, native Subagent, or Task Swarm owns its execution Threads. The
supervisor of a native child is its parent Thread. Persistent participants
are peers. Only an explicit delegation establishes supervision.
Peer messages carry information and grant no control rights.

A Task is the shared outcome. Each configured participant instance has its
own handle and internal Thread. Guild registers the entire roster atomically
and starts all participants concurrently with the original Task.
Repeated participant profile IDs designate separate instances. Default
handles start at `<profile-slug>-1` in each Task. The roster, execution
Thread and mentions use the same handle. Explicit handles remain unique
within the Task. Each participant
can add persistent teammates from the configured Profiles. Authorized
Members can also add participants. A participant can use native Subagents
for temporary work within its authority. A child does not join the roster.

Active swarms lists accessible conversations, including those waiting for messages. Each entry opens the conversation and live roster. The linked Task opens separately. Adding a participant starts one more instance with its own handle and Thread. The template count stays unchanged.

Task-linked swarm messages belong to the swarm conversation. Public peer coordination appears there, while direct messages remain private. Human Task comments, explicit agent updates, decisions and Task events appear on the Task. A mention links to the message in its own conversation.

A Swarm template owns its member Profiles. Each has its own prompt, model and tool policy. Adding a copy of a standalone Profile copies its configuration and leaves its memory and conversations separate. Each participant uses a session scoped to that swarm run. Only standalone agents offer a persistent session across requests. Swarm execution has no turn budget.

An ordinary Turn ends in idle. A participant remains reachable. A direct
message or explicit mention wakes its recipient. Active teammates receive
public messages at the next available steering boundary. Idle participants
read the accumulated timeline on their next Turn. An unaddressed human
comment wakes the team. A direct message stays within its conversation.
Task status describes the outcome and does not retire the roster. Starting a
roster and finishing a Turn leave card status unchanged.

### Swarm idle and controller decisions

Each Swarm instance records its activity independently of Task status.
Two consecutive quiet observations establish one durable `swarm.idle`
event. Running Turns, admissions, pending peer messages and queued
steering or delegation work prevent idle. Pause suspends the handoff.
Further activity supersedes the event. An idle instance stays reachable.

For a Task assignment the originating coordinator receives an internal
Turn under the creator's current access. Its command ID is the event ID,
so recovery can retry admission without repeating the Turn. The controller
can inspect shared evidence, address peers or change the card under normal
review rules. Guild rejects a status change from a superseded idle Turn.
The corresponding status event identifies the idle cycle. A standalone
instance has no implicit coordinator. Linking a Task grants no new access
and does not subscribe its coordinator.

Explicit structured assignments carry a brief, result contract and
acknowledgement. Their lifecycle is separate from Task status. Public
questions accept a human reply and wake the requesting participant.

A new worker can receive a completed result selected by its supervisor
from the same Task. The recipient reads it through the assignment tool.
A fresh external worker may target an authorized Team Machine and request
an isolated Git worktree at a full commit ID in the runner's configured
repository. An isolated request cannot select another directory.
The runner keeps the branch and checkout for the Thread across Turns.
A handoff to a fresh worker carries the selected result and commit reference.
Local edits and provider sessions remain on the originating Machine.

### Task assignment and activity

A Task can go directly to an individual Profile or to a Swarm. A Swarm has
at least two instances. Profile prompts and capabilities define their work. A Task keeps a single chronological
timeline of comments and events, including agent messages, decisions,
assignment changes and status changes. A human comment can wake the team in any
column, including Done, without reopening the Task. Mentions, direct messages,
and results reach their recipients regardless of Task status. Explicit pause,
retirement, reassignment and deletion control execution.

A Member can read a decision on the Task without changing the Profile.
An administrator can review and edit a public reply to a worker before saving
it as a shared topic note. Only the approved text enters Profile memory.

### Collaboration inside a Task

Participants coordinate through the Task timeline, threads and direct
messages. Ownership and disagreements can be discussed in ordinary
messages. No work claim, assignment acknowledgement or dispute resolution
is required for Task review or completion.

After a server restart, the Swarm monitor reconciles a hosted member only when the latest run for the same chat, profile and user started after the member claimed its Turn and finished successfully. The Turn number guards against a concurrent resume. Pending direct messages wake the member without publishing their contents on the Task board.

### Steering and human review

A Member with Task write access can address one participant, or
the entire Task. Each instruction records the author, text, scope, revision,
and intended recipients. A paused recipient keeps its queued instruction.
The next Turn claim takes queued instructions in revision order. Its Turn
number records that handoff. It does not assert compliance. A worker cannot
submit a result while a new instruction waits for its next Turn. A new
worker inherits Task-wide instructions on its first Turn.

The Task detail snapshot shows writers each assignment, its supervisor,
source assignment, result, acknowledgement and applicable revisions. The
peer roster excludes this review data. Task-wide steering marks earlier
completed results stale. Worker steering affects that worker's earlier
results. A request for changes can identify one completed assignment for
the team to revisit. A stale result stays available for comparison. The
reviewer requests fresh work or records why the earlier evidence still
applies. Independent verification requirements still apply.

Agents can keep working during review. Changes to shared work or artifacts advance the review revision. Review uses the revision of the evidence displayed to the reviewer. A
concurrent submission, acknowledgement or instruction invalidates that
version. The review comment and Task state change commit together.
An acknowledgement records receipt by a supervisor. A human decision
and an approval to execute a Tool remain separate.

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
