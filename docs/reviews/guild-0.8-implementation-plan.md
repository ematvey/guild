# Guild 0.8.0 implementation plan

Replace the TypeScript server with a Go server in verified stages. Keep the current server as the behavior reference and rollback candidate while bringing up Go in an isolated dev deployment. Implement the agreed product changes in Go. If release timing forces TypeScript to ship first, make that a separate release decision and limit duplicate work to the fixes required for that release.

Support both a fresh installation and an in-place upgrade from the 0.7 line. The operator chooses a low-activity cutover window. Queue draining is optional. The stable release target is `0.8.0`. Use the repository's normal release workflow and the stable PR title `Release 0.8.0`. Keep product version files on the development branch governed by the existing version policy.

The [decision record](guild-regression-review.md) defines the agreed behavior. The [questionnaire](guild-regression-questionnaire.md) identifies choices that still need an owner or answer. Read [AGENTS.md](../../AGENTS.md), the [domain model](../domain/README.md), the [deployment guide](../deploy-nuances.md), and the [protocol contracts](../../protocol/README.md) before implementation. Use the pre-experiment baseline `2cd1be6f` to reconstruct workflows such as App functions, history tools, and Skills injection. Use the experiment branch to understand current kagent behavior and persisted state.

## Ownership and compatibility

| Component | Owns |
| --- | --- |
| Guild Go server and PostgreSQL | Member identity links and authorization, workspace settings, Thread history and files, Turn commands and queue, Routine schedules and delivery, Apps and viewer permissions, and operational token-count reporting. |
| kagent and the selected Harness | Execution Sessions and Tasks, model and tool loop, runtime context and compaction, and any optional telemetry the Harness reports. |
| Agent Gateway and its connection services | Model routing, provider credentials, spend accounting and limits, organization and personal MCP discovery and dispatch, and upstream connection credentials. |
| Work, Control Center, and paired Machine clients | Product surfaces and Machine operations against existing or explicitly revised contracts. |

- Keep `protocol/*.schema.json` and fixtures authoritative for retained REST, member WebSocket, and Machine contracts. Run compatibility tests with existing clients before changing a shipped field or tag. Follow the repository deprecation policy for intentional removals. Preserve URL-driven navigation.
- Send all changing operational and Thread state over the member WebSocket. Preserve full sync, reconnect, sequence and deduplication behavior. For new Thread events or frames, update the schemas, fixtures, Rust and TypeScript types, feed and sync classifications, and client handlers together.
- Keep PostgreSQL migrations compatible with both an empty database and representative old data. Preserve identifiers, access, time zones, history, and object references. Prefer additive migrations through rollout and establish the database compatibility boundary for rollback before destructive cleanup.
- Preserve existing authorization boundaries and exact-call approvals for Apps, Machine actions, and other approval-required tools. Derive Member and Actor authority at trusted boundaries. Keep credentials and installation data outside the repo.
- Give one live server version authority to claim Turns and dispatch Routine occurrences for an installation. Run both implementations for comparison only against isolated data or with dispatch disabled on the comparison side.

## Milestone 1 · Establish the baseline and Go entry point

1. Choose the task worktree. Inventory the existing production entry points in `apps/server/src/platform/http/register.ts`, the hub and Machine dispatch paths, runtime jobs, and the chart. Mark each as retained, replaced, or retired with the associated decision ID. Include currently shipped aliases and the active desktop and CLI callers.
2. Obtain a representative sanitized 0.7.15 fixture. Include an existing Member, a legacy Agent and long Thread with artifacts, a queued or interrupted command, a data-backed App with viewer grants, a paused Routine and a native-linked Routine, and a saved remote-image policy. Include historical coordinator records and valid object references. Use a disposable matching installation for dependencies.
3. Create a Go server entry point and build target. Start with configuration, Postgres migration and connection lifecycle, health, SSO, and a test deployment. Keep one migration authority at a time. Build the Go and TypeScript comparison environments from explicit commits and pin their images.

**Exit check.** The Go server boots on empty and upgraded databases. The retained contract inventory and baseline fixture have explicit expected outcomes. The test deployment can connect to its scoped kagent, Gateway, PostgreSQL and object storage.

## Milestone 2 · Hosted Thread vertical slice

1. Implement SSO-only Member login. Verify required IdP credentials and persist the identity link before issuing a Guild session. Surface missing refresh token or unusable ID token at sign-in. Exercise a fresh login and token refresh. Retire password routes and UI once SSO bootstrap and upgrade cases are verified.
2. Add separate Control Center settings for the kagent Agent handling new Threads and the Agent executing Routines. Default-mode members have no Agent picker. Preserve active Session targets and raise an actionable configuration error when the required target is missing.
3. Port Thread authorization, durable Turn admission, kagent A2A projection, and member WebSocket sync. Persist command identity before upstream dispatch. Reconcile uncertain submissions using the original message identity and upstream Task state before any retry. Preserve terminal settlement, active-Task Stop, Run history, and attachment access.
4. When an existing Thread needs a replacement Session, persist one **“Session was restored from transcript”** event and render it like compaction. Port the baseline `thread_history` and `thread_search` behavior for full, access-controlled retrieval. Restore ordinary unread, busy, and queue transitions through the socket.
5. Implement **Remove** for pending inputs and **Stop and send** for a selected input. Cancel the active Task, await terminal settlement, and dispatch the selected input once in the same Session. Preserve that intent through restart. Ordinary queue order is FIFO. Verify there is always a visible pending chip or journaled message as admission advances.

**Exit check.** An existing Work client signs in, starts or continues a Thread, sees streamed output and tool activity, refreshes into the same history, cancels work, and restores a missing Session. Race tests cover reconnect, cancellation, delayed admission, duplicate requests, and queue-to-transcript projection.

## Milestone 3 · Capability parity

These workstreams can proceed independently once the Turn, ownership, and event contracts from Milestone 2 are stable.

| Workstream | Implement and verify |
| --- | --- |
| **Apps and OpenUI (G01–G03)** | Restore existing App data functions and chat-driven discovery, publishing, update, and sharing. Connect calls to the supported Gateway tool path while preserving viewer reach, App version grants, confirmations, audit, and revocation. Restore OpenUI guidance and component grammar when Generated UI is enabled. Verify live App list updates and an OpenUI action through the normal client. |
| **System instructions and Skills (G13)** | Assemble current instructions in Guild per Turn through the AgentTemplate system-prompt placeholder. Restore baseline Skills discovery and injection and include the Project's `AGENTS.md` for bound Threads. Verify the harness applies the content at system level and concurrent Threads receive only their own instructions. |
| **Files and Machines (G14–G15)** | Automatically provide current attachments and access to earlier Thread files. Automatically deliver Agent output files on a file-less turn. Support audio parts and verify native interpretation where the Harness and model can accept them. Mirror local read, write, edit, and exec in paired Project tools. Cover exact-byte transfer, file scoping, approval, offline behavior, and client version compatibility. |
| **Compaction and occupancy (G11, G16)** | Support a verified manual command from an active Session Harness with a recognized `guild.dev/compaction-command` annotation. Gate the UI and revalidate on the server. Confirm the actual result before persisting a compaction event. Implement the optional occupancy A2A extension with Session, occupied tokens, and context limit. Only a valid current reading shows the meter. Verify propagation through kagent and invalidation after compaction or replacement. |
| **Gateway, connectors, and proxy (G18)** | Preserve the Guild-facing OpenAI model list and chat completions endpoints and Anthropic messages endpoint for existing clients. Exercise authentication, streaming, model aliases, and error behavior against real client fixtures. Retire the direct integration HTTP API. Expose one member-filtered personal MCP endpoint through Gateway. Agents discover and use allowed tools. Members manage connections. Verify multiple upstreams, naming collisions, revocation, and identity isolation. |
| **Control Center and remote images (G06, G19)** | Restore Org admin editing of workspace name and logo. Keep telemetry on and remove the toggle and write path. Default remote images to Auto and preserve saved policy where practical. If an operator setting is needed to carry policy forward, verify and document the upgrade mapping. |

**Exit check.** Each workstream has an end-to-end check through its existing user entry point, plus negative cases for access, unavailable capabilities, or unsupported clients. Record the first Harness and model verified for each optional capability in [Harness authoring](../harnesses.md).

## Milestone 4 · Routines, reporting, and cleanup

1. **Routines.** Store Member-owned recurring Routines and their delivery Thread link in Guild. Provide create, view, edit, pause, resume, Run now, and delete in Guild. Claim a due occurrence durably and drive the configured kagent Agent through the hosted Task path. Use a stable occurrence identity across restart and reconcile uncertain outcomes. Retire one-time reminders. Disable any already-linked native schedule before enabling the corresponding Guild scheduler and preserve history. Verify restart, concurrency, and ownership changes cannot schedule one occurrence twice.
2. **Unattended policy.** Deny any action that would require a Member decision and return the denial to the runtime. Keep the current Run UI accessible to the owner. On a terminal failure, post one notice in the delivery Thread. Pause after three consecutive failed scheduled runs before dispatching another scheduled run and expose the paused state. A success resets the count. Let members resume. Agent-level recovery inside a run is allowed under normal policy. Whole-occurrence retries are outside this scope.
3. **Usage.** Persist reported input and output token counts once per execution in PostgreSQL and serve aggregates to the existing Usage UI. Preserve unknown readings as unknown. Keep Gateway authoritative for spend and limits. Remove the ClickHouse dependency across the server, configuration, and chart. Account for ClickHouse-backed Activity, traces, and Skill reads before retiring their paths or providing replacements.
4. **Retired subsystems.** Follow the [cleanup workstream](guild-regression-review.md#080-cleanup-plan). Remove the old integration broker after replacing or retiring its live socket projection. Remove native schedule migration, the retired Guild coordinator and worker management paths, and obsolete auth and settings. Preserve coordinator and worker history during migration and mark it for future cleanup. Keep historical readers that are still needed.

**Exit check.** The dev installation runs with no Guild ClickHouse dependency. The PostgreSQL Usage UI reports known hosted token counts once. Routines continue after restart, enforce unattended denials and auto-pause, and have no duplicate native schedule. Archived records survive migration.

## Milestone 5 · Rehearsal and release gates

- Run focused Go and integration tests after each milestone. Run the protocol, desktop, and Rust checks as relevant. Wire the Go server checks into the repository's standard local gate and run `scripts/check.sh` before release. A test that skipped because of a missing service is not evidence that its contract passed.
- Build the server image with the bundled frontend and roll the dev installation through Helm using the repository's deployment procedure. Verify ready replicas and the served bundle, then exercise Work, Control Center, paired Machines, and proxy callers through the dev origin.
- Rehearse a clean install and an in-place upgrade against representative state. Before taking over live dispatch, account for each linked native schedule. Stop old admission at the switch. Record the disposition of unresolved pre-cutover commands and avoid blindly replaying ambiguous work. A drained queue is not required.
- Test rollback from the planned cutover point. Document which schema changes allow returning to the TypeScript deployment, which schedule owner resumes, and how pending work will be reconciled. External actions already taken remain external side effects. Preserve backups and data needed for recovery.
- Produce a sign-off matrix with the G01–G19 status, test evidence, upgrade results, and explicit deferrals. Verify that there is no remaining 0.8.0 blocker before using the stable release workflow. This plan authorizes implementation and dev verification. Production rollout follows the existing release authorization rules.

## Decisions to resolve alongside implementation

Proceed on the agreed milestones while resolving the items that affect each workstream.

- Confirm the minimum paired-client version and what to do with unmapped legacy shared Agents. Preserve their history and avoid silently routing their work to the default Agent.
- Confirm which legacy Skill operations and workspace-file access need to remain visible, which existing personal MCP connections require migration, and where Members manage new connections. Resolve the CLI `--model` compatibility behavior.
- Confirm budget dimensions and limit feedback, historical usage retention, the first production Harnesses to certify, and where traces and Skill analytics land after ClickHouse removal.
- Obtain the representative upgrade fixture and identify the release approver and rollback owner. Record that evidence in the implementation handoff.
