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

## Supervision and assignments

A Thread has one ownership kind. Personal Chats contains user roots. A Profile,
Routine, native Subagent, or Task Swarm owns its execution Threads. The
supervisor of a native child is its parent Thread. A Swarm worker reports to
the member that delegated its assignment. The Lead is the root of the Task
Swarm. Peer messages carry information and grant no control rights.

A Task is the shared business outcome. A Swarm member has a persistent
Thread and may receive successive assignments. Each assignment has its own
ID, brief, optional JSON Schema, result, and acknowledgement. A Turn can
end while the assignment remains open. A supervisor can start a permitted
participant, pause or retire its subtree, and continue a worker after
acknowledgement. Profile invocation rules and Team access apply at spawn
and continuation. A blocked Task suppresses dispatch and retains the roster.

A worker uses `task_swarm_assignment` to list work, ask a public question,
or submit a result. A Member with Task write access answers by replying to
the question on the Task Message Board. The reply wakes the requesting
worker. An explicit decision answer names the assignment and question.
Only the first answer succeeds. A stale explicit answer posts no comment.
A decision does not grant Tool approval. A worker waits for active
native children, human answers, and acknowledgement of child results before
submission. An external worker without the assignment tool can submit the assignment ID
and result as a JSON object in its final reply. Only the currently working
Turn can settle the assignment through a final reply. Progress text leaves work open.
A rejected result leaves the assignment open. Only the direct
supervisor can acknowledge it. Guild retries missed start and result
notifications, interrupted assignments after resume, and pending human answers.
Resuming a swarm or a member dispatches queued instructions, answers and unread results immediately. The recovery sweep retries missed dispatches.
After resume, the interrupted Turn cannot complete the idle worker or its replacement.
Retirement cannot acknowledge a descendant's unread result. A cancellation
inside a retired subtree needs no acknowledgement from its retired supervisor.
Closing a Task as done requires settled assignments, acknowledged results,
and no active native children.

A new worker can receive a completed result selected by its supervisor
from the same Task. The recipient reads it through the assignment tool.
A fresh external worker may target an authorized Team Machine and request
an isolated Git worktree at a full commit ID in the runner's configured
repository. An isolated request cannot select another directory.
The runner keeps the branch and checkout for the Thread across Turns.
A handoff to a fresh worker carries the selected result and commit reference.
Local edits and provider sessions remain on the originating Machine.

### Coordination strategy

A Swarm supplies the strategy for a new Task. Editing a Swarm leaves existing
assignments intact. In adaptive mode the working Lead selects a strategy and
records the reason with the assignment tool. The Task displays the selection
and reason. The Lead chooses once, before delegating or requesting review.

- **Lead alone** keeps dependent work in one Thread and prevents adding Task workers.
- **Delegate work** requires completed, acknowledged worker output before review.
- **Independent check** requires the Lead to hand each current direct output to
  a fresh worker through its source assignment. The checker returns a verdict
  and evidence. The latest check must pass and be acknowledged. An independent
  Thread may use the same Profile as the original worker.

A Member can read a decision on the Task without changing the Profile.
An administrator can review and edit a public reply to a worker before saving
it as a shared topic note. Only the approved text enters Profile memory.

### Collaboration inside a Task

A Member or coordinator assigning a Swarm can override its execution strategy and choose how peers interact for that Task. A solo Lead works without peers. Independent workers report separately. Collaborative workers exchange findings directly. Adversarial workers compare competing claims. Pipeline workers claim successive stages as dependencies finish. Shared workspace workers revise common documents. An independent check requires verified execution and a fresh verifier. With adaptive collaboration the Lead can choose and explain an approach before spawning. Interaction guides the agents. The execution strategy enforces delegation and verification rules.

A message or direct reply needs no new assignment. Workers can discover and claim Task-local work, add dependencies on existing items, transfer ownership to a teammate and record results. Failed or retired owners release unfinished items. Ownership of a work item grants no additional permissions.

The Task holds versioned text artifacts, facts and decisions with evidence references. A writer supplies the current revision to amend one. Disputes identify the contested version and retain counterevidence. Only the Lead resolves a dispute, against the latest revision. The Task cannot enter review or complete while shared work or disputes remain open. The Task detail stream carries this state, including previous versions and agent activity. Task readers can see this shared material. Agents must keep restricted information out of it.

After a server restart, the Swarm monitor reconciles a hosted member only when the latest run for the same chat, profile and user started after the member claimed its Turn and finished successfully. The Turn number guards against a concurrent resume. Pending direct messages wake the member without publishing their contents on the Task board.

### Steering and human review

A Member with Task write access can address the Lead, one active worker, or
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
the Lead to revisit. A stale result stays available for comparison. The
reviewer requests fresh work or records why the earlier evidence still
applies. Independent verification requirements still apply.

Review uses the revision of the evidence displayed to the reviewer. A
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

A cancelled lead Turn records a failure only when its claim transitions to failed.
Pause and retirement retain their committed status and do not emit a task failure.
