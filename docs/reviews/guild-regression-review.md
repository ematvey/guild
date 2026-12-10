# Guild kagent experiment regression review

**Baseline** `2cd1be6f`, the parent of the first kagent experiment commit.

**Review target** `experiment/kagent-guild` at `6fe2111d`. The original review and test run used `405b947c`. The intervening release-preparation commit changes the chart, documentation, schema descriptions and data-access organization. The runtime diff does not restore the product paths below.

Guild still has working chat, Apps, Routine and administrative surfaces, but several now expose only part of the original workflow. The clearest examples are Apps that open without their live data, an OpenUI renderer whose default hosted prompt no longer teaches the format, and archived Agents whose upstream schedules can continue to execute. Replacing the runtime is an architectural decision. Preserving, delegating or retiring each affected workflow is a separate product decision.

**Evidence** findings below are based on baseline and branch source. The desktop suite passed 756 tests, including 23 OpenUI renderer tests, and the server typecheck passed. The server test run passed 250 tests in 30 suites. Another 33 suites failed during initialization, including suites that require shared RustFS credentials. No deployed instance or representative upgrade dataset was exercised. Priority reflects the impact if the workflow is in use. Deployment configuration and upstream behavior can change the impact.

## Generated UI and Apps

| ID | Change and impact | Evidence and acceptance check |
|---|---|---|
| G01 | **High. Existing data-backed Apps open without working data functions.** Static HTML can still load. Every App detail response supplies an empty function list and the execution route is gone. Both read and write functions are affected, including confirmation and remembered grants. | Guild [App routes](../../apps/server/src/platform/http/apps.ts#L161) and [iframe bridge](../../apps/desktop/src/views/apps/bridge.ts#L90). Open a pre-existing static App and a data-backed App as owner and shared viewer. Verify live read results, denied reach, write confirmation and grant revocation. |
| G02 | **High. The Create App chat cannot publish through built-in Guild tools.** The control still starts a chat. The old App tools survive as catalog labels, but their implementations were removed and the managed Guild catalog supplies Project tools. The regression also covers Agent-driven App discovery, inspection, function calls and access changes. | [Create App](../../apps/desktop/src/views/thread/Thread.tsx#L744), [legacy tool metadata](../../apps/server/src/platform/http/agents.ts#L118) and [managed tool catalog](../../apps/server/src/harness/kagent.ts#L678). Start at Create App, publish an App, find it in the live list, reopen it and share it. |
| G03 | **High. OpenUI authoring is no longer automatic.** The baseline injected the fence syntax and component library when Generated UI was enabled. Managed prompt provisioning no longer uses the persisted flag. Existing valid blocks render, and a manually instructed template can still emit them. | [Managed prompt](../../apps/server/src/harness/kagent.ts#L233) and [capability contract](../../docs/domain/004-capabilities.md#L127). Test an enabled and disabled Agent through normal provisioning, including a generated chart and an action that returns input to chat. |

## Identity, migration and privacy

| ID | Change and impact | Evidence and acceptance check |
|---|---|---|
| G04 | **High. Successful authentication can lead to universal hosted-turn rejection.** With an IdP configured, password sign-in issues a Guild session but admission requires OIDC. A fresh OIDC login without a refresh token can also succeed without creating the identity record admission requires. Native Routines require OIDC even where tokenless chat is allowed. | [Password login](../../apps/server/src/platform/http/auth.ts#L64), [OIDC login](../../apps/server/src/platform/http/oidc.ts#L345), [admission](../../apps/server/src/platform/idp-recheck.ts#L103) and [schedule identity](../../apps/server/src/harness/kagent-schedules.ts#L160). Exercise each supported login type through its first chat and Routine action. Unsupported combinations need clear status before the user sends work. |
| G05 | **High. Existing Agents and Threads can lose the ability to continue.** Turn admission requires an Agent mapping. A legacy Thread opening its first kagent Session supplies up to 12 prior user or assistant messages at 1,000 characters each. The earlier transcript remains visible while the Agent lacks older messages and tool history. Pre-cutover in-flight or queued commands fall outside hosted startup recovery. | [Agent mapping](../../apps/server/src/harness/kagent-turns.ts#L175), [history transfer](../../apps/server/src/harness/kagent-turns.ts#L265) and [recovery](../../apps/server/src/harness/kagent-turns.ts#L910). Upgrade a dataset containing mapped and unmapped Agents, long Threads, and pending work. Check continuation and the disposition of every old command. |
| G06 | **High. Remote-image privacy can change at upgrade.** The deployment setting replaces the saved org policy and defaults to `auto`. An org previously on `click` or `never` can begin contacting third-party image hosts unless the operator carries its policy forward. | [Config](../../apps/server/src/config.ts#L312) and [workspace frame](../../apps/server/src/hub/workspace.ts#L93). Upgrade with each legacy policy and verify actual browser requests before interaction. |

## Routines and unattended work

| ID | Change and impact | Evidence and acceptance check |
|---|---|---|
| G07 | **High. Existing recurring Routines can stop until migration.** Eligible cron Routines require a mapped Agent and creator OIDC login or an explicit migration. One-time reminders cannot be created or migrated into the native path, and existing reminders cannot run through it. The Guild UI also lost create, edit, pause, resume and delete controls. Linked cron management APIs exist. | [Migration and trigger](../../apps/server/src/harness/kagent-schedules.ts#L299) and [Routine UI](../../apps/desktop/src/views/agents/AgentRoutines.tsx#L309). Exercise recurring and one-time examples across cutover, including creators who never log in again. Check time zone, pause state, run history and delivery. |
| G08 | **High. Native schedules can outlive their Agent or local Routine.** Archive and delete do not stop native schedules. Guild checks Agent activity at projection time, after upstream work may already have run. Migration also creates upstream before linking locally, so concurrent deletion or editing can orphan the schedule or carry stale configuration. | [Agent lifecycle](../../apps/server/src/platform/http/agents.ts#L485) and [schedule service](../../apps/server/src/harness/kagent-schedules.ts#L316). Check the upstream schedule and absence of subsequent executions after archive or delete. Exercise migration concurrently with edit and delete. |
| G09 | **Medium. Routine operations lose visibility and recovery behavior.** In-progress executions and approvals stay in kagent. Guild projects terminal outcomes. The baseline had retries, repeated-failure auto-pause and user notices. Equivalent upstream behavior was not verified. | [Execution contract](../../docs/domain/003-execution.md#L78) and [terminal projection](../../apps/server/src/harness/kagent-schedules.ts#L398). Run a slow, approval-blocked and repeatedly failing Routine. Verify where operators see status, receive notices and intervene. |
| G10 | **Medium. Coordinator and delegated work become historical.** Coordinator records remain readable, while pause and reevaluation reject requests. The old Guild worker delegation, result delivery and reflection loop have no equivalent in this branch. | [Coordinator routes](../../apps/server/src/platform/http/agents.ts#L326) and [ADR index](../../docs/adr/README.md#L12). If required, exercise assignment, background work, child result delivery, follow-up and durable memory under the chosen owner. |

## Chat, context, files and Machines

| ID | Change and impact | Evidence and acceptance check |
|---|---|---|
| G11 | **Medium. Steer and manual compact report behavior they do not provide.** The composer exposes Steer, but hosted submission ignores that mode and the queued-item endpoint always conflicts. Compact returns success with no task and can produce a misleading “No compaction was needed” toast. | [Composer](../../apps/desktop/src/views/thread/thread-composer.tsx#L404), [steer and compact routes](../../apps/server/src/platform/http/chats.ts#L377). Test both steering entry points mid-turn and check that compaction either runs or gives accurate feedback. |
| G12 | **Medium. A queued message can disappear during admission.** Thread capture reads events before the queue. Claim removes queue eligibility before message journaling. A socket snapshot between these operations can contain neither the chip nor its message. | [Thread capture](../../apps/server/src/chats/thread-state.ts#L75) and [message journaling](../../apps/server/src/harness/kagent-turns.ts#L317). Advance a command during capture and verify the client always has a visible representation, including after reconnect. |
| G13 | **Medium. Project instructions, Skills discovery and legacy workspace files lose their hosted path.** Stored Project instructions and the automatic Guild Skills index are omitted. Explicit Skill text can still travel in the member message, and device Skill sync survives. The old hosted search, install-on-use and publishing tools and legacy Agent Files browser were removed. | [Turn input](../../apps/server/src/chats/submit-turn.ts#L109), [hosted assembly](../../apps/server/src/harness/kagent-turns.ts#L283) and [Skills contract](../../docs/SRS.md#L454). Verify execution uses a saved Project instruction and a required Skill. Account for old workspace files before cutover. |
| G14 | **Medium. File and media behavior narrows.** Native attachment forwarding is limited to PNG, JPEG, WebP and GIF with an 8 MiB aggregate limit. Native audio and legacy sandbox materialization are gone. Other binaries depend on configured hosted file access. The turn advertises the file bridge only when the current message has an attachment, leaving a file-less turn without that upload guidance. | [Media assembly](../../apps/server/src/chats/turn-text.ts#L54) and [file bridge](../../apps/server/src/harness/kagent-turns.ts#L308). Test audio, a large image, a binary file, a previous-turn attachment and “create and attach a file” in an empty Thread. Cover managed and external Agents separately. |
| G15 | **Medium. Paired Project tools require newer client operations and cover fewer workflows.** Hosted binding exposes Project status, text read, text write and command execution. Older paired binaries lack the new text operations. The old bridge’s exact-byte reads, binary transfer to the paired machine, and per-path metadata are absent from the binding. Direct directory listing was unsupported in the old bridge and is a new capability. | [Tool definitions](../../apps/server/src/platform/http/machine-tools.ts#L29) and [machine link](../../crates/app-server/src/machine_link.rs#L443). Verify the supported client/server version pairings, offline messaging, and the Project operations required in practice. |
| G16 | **Medium. Context usage can go blank or freeze.** The meter still reads legacy Pi entries. New hosted Threads lack those measurements and migrated Threads can show stale data. | [Context usage](../../apps/server/src/chats/context-usage.ts#L51). Check a new hosted Thread and a migrated one as context grows. Confirm whether Guild can obtain actual context occupancy from the harness. |

## Operator surfaces, API and accounting

| ID | Change and impact | Evidence and acceptance check |
|---|---|---|
| G17 | **High. Guild Usage and cost control lose the old hosted data path.** Hosted completion reports zero cost to Guild. Guild’s dashboards query the old ledger and the old provider quota path is gone. Gateway reporting and limits were not verified. | [Hosted outcome](../../apps/server/src/harness/kagent-turns.ts#L851), [Usage endpoint](../../apps/server/src/platform/http/usage.ts#L79) and [product contract](../../docs/PRD.md#L320). Compare usage by Member, Team and model across a known request and verify the agreed limit is enforced before spend. |
| G18 | **Medium. Existing connectors and API clients need a migration contract.** Guild removes personal MCP CRUD/OAuth, the member integration script API, plugin catalogs, integration administration and the OpenAI/Anthropic-compatible routes. Moving providers and connectors to Gateway is documented. Existing Guild URLs and saved connections lack a compatibility path here. The CLI model option survives while the hosted model comes from the selected Agent. | [Route registration](../../apps/server/src/platform/http/register.ts#L61), [CLI request](../../crates/app-server/src/cloud.rs#L173) and [Agent binding](../../apps/server/src/harness/kagent-turns.ts#L175). Inventory actual callers, then verify supported old clients or migrate them to validated endpoints and credentials. |
| G19 | **Medium. Configuration ownership changed before all old surfaces were reconciled.** Legacy Agent fields can still be written while hosted execution uses kagent AgentTemplates. Control Center lost the legacy Agent creation and workspace browsing views and several settings panels. A new managed Agent creation flow exists. Workspace name, logo and telemetry write APIs survive without their old panels. | [Legacy Agent settings](../../apps/server/src/platform/http/agents.ts#L454), [managed creation UI](../../apps/control-center/src/ControlSettings.tsx#L721) and [Org APIs](../../apps/server/src/platform/http/org.ts#L222). For each setting, verify the visible control changes the behavior it describes, or identify its new operator entry point. |

## G01–G03 decision

Restore Apps and Generated UI under the updated safe-tools-only and visibility contract. All three fixes are required and pending implementation.

- **G01 · Existing Apps (safe tools only, no confirmations).** Restore live data functions for published Apps routed through `cmd/guild-gateway`, restricted strictly to **safe (`read`-class, non-`always_ask`) tools** — Apps never invoke `write`/`admin`/confirmation-gated tools, never display confirmation dialogs, and never store standing App grants. Show each Member whether they can access/run each App (ready vs missing Team grant vs unconnected required personal OAuth account) and show App owners/editors a **simulated access check per IdP Team** based on the App's declared tools.
- **G02 · App authoring.** Restore the Create App flow from chat through publishing and opening. Reject any `write`/`admin`/`always_ask` tool at `publish_app`. Restore the built-in tools for inspecting, updating, and sharing Apps. Verify the published App appears in the live Apps list with accurate Member readiness and owner Team simulation.
- **G03 · Generated UI.** Include the OpenUI instructions and component library for Guild-managed Agents with Generated UI enabled. Verify that an enabled Agent emits valid OpenUI and that its interactive actions work in chat.

The implementation uses the new hosted runtime and `cmd/guild-gateway`. Viewer reach, safe-tool validation, and per-Team access simulation remain the contract.

## G04 decision

Guild member sign-in, Roles (`admin`/`member`), and **Team memberships** are owned by the configured OIDC identity provider (Keycloak). Remove password sign-in and local Team/Role editing; project Teams and Roles read-only into Guild and `cmd/guild-gateway`. Before completing first sign-in, Guild verifies the required IdP credentials and persists the member's identity link, including the refresh token and a usable ID token. If a required credential is missing, sign-in fails with an actionable explanation. A configured IdP must issue a refresh token on first login and return a usable ID token when Guild refreshes it.

Verify first sign-in, IdP Team/Role projection, the first hosted Turn and Routine action, and both actions after ID token expiry. Check that a missing required credential produces a sign-in error. Implementation is pending.

## G05 decision

An administrator selects the Agent for new Threads in Guild settings. Members have no Agent picker in default mode. Future support for driving different Agents is optional. When an existing Thread needs a new kagent Session, Guild records “Session was restored from transcript” in Thread history and displays it like a compaction event. The Agent reads and searches the full Thread history through Guild-provided tools based on the pre-experiment implementation. These decisions are pending implementation. Legacy queued and in-flight work still needs a cutover decision. See [runtime admission](../adr/0003-kagent-hosted-runtime.md) and [Thread continuity](../adr/0004-thread-history-and-a2a-projection.md).

## G06 decision

Use `auto` as the default remote-image policy. Preserve and apply an existing organization's saved choice when that can be done without complicating the architecture. If preserving it would add architectural complexity, document the trade-off and how operators can carry the choice forward before cutover. Implementation is pending.

## G07 decision

Members must be able to manage recurring Routines in Guild, subject to their Routine permissions. Guild provides the controls to create, view, edit, pause, resume, run now and delete recurring Routines. Guild stores and schedules recurring Routines in its database. When a Routine is due, Guild submits a Task to the configured kagent Agent through the hosted execution path used for Threads. kagent runs the Task. Implementation is pending.

One-time reminders may be retired. Existing Guild recurring Routines stay in Guild; creator sign-in is no longer a trigger for migrating them to native kagent schedules. Routines already linked to a native kagent schedule need a cutover plan that preserves history and prevents duplicate execution before Guild takes over scheduling.

## G08 decision

Refactor Routines as Member-owned scheduled work with delivery linked to a Guild Thread. Remove the legacy Guild Agent link from Routine ownership, management, and delivery. Guild settings hold a kagent Agent reference for Routine execution and a separate reference for user Threads. The kagent Agent is the execution target. If it is missing, Guild surfaces a configuration error for the affected capability and preserves the Member's Routine and Thread history.

The refactor is pending. Verify that Members can manage Routines independently of legacy Guild Agents, that results reach the configured Thread, and that a missing execution target produces the expected error. Verify that concurrent edits, deletion, restart, and cutover from a native schedule cannot dispatch the same occurrence twice. See [runtime and scheduling ownership](../adr/0003-kagent-hosted-runtime.md).

## G09 decision

Routine runs are unattended. An action that policy permits can proceed. An action the judge denies or the runtime would send to a Member for approval is automatically denied. Return the denial to the runtime as the action outcome. A Routine never waits for a Member decision or creates a Member approval request. Implementation is pending.

Members can access their own Routine runs through the existing Guild surfaces. Keep the current run UI for this scope. Post a failure notice in the delivery Thread when a run ends unsuccessfully. Guild pauses the Routine after three consecutive failed scheduled runs before dispatching another scheduled occurrence. Expose the paused status to the Member and let the Member resume it.

The Agent can recover or retry permitted actions within a run, subject to runtime policy. Count the final outcome of each scheduled run toward auto-pause. A successful run resets the consecutive-failure count. A separate policy to rerun an entire failed occurrence is outside this decision.

## G10 decision

Retire the Guild-managed background workers and coordinator for now. Remove their execution and management paths. Preserve their history during migration and mark it for future cleanup. Verify that retired work cannot start and that migration retains the historical records. Implementation is pending.

## G11 decision

Replace Steer with **Stop and send**. Guild requests cancellation of the current kagent Task, waits for terminal settlement, and sends the selected message once as a new Task in the same Session. Keep ordinary queued follow-ups available. Verify that the selected message survives cancellation and server restart and cannot be submitted twice. Implementation is pending.

Real context compaction remains required. The standard A2A API has cancellation and message submission but no compaction operation. The stock kagent harness supports automatic compaction through its Harness resource. Manual compaction is available only when Guild recognizes the active Session Harness’s `guild.dev/compaction-command` annotation. Guild sends the registered syntax unchanged and shows a durable Thread compaction event after the harness confirms success. See the [manual compaction contract](../adr/0004-thread-history-and-a2a-projection.md#manual-compaction). See [kagent context management](https://kagent.dev/docs/kagent/latest/agents/context-management/) and [A2A operations](https://a2a-protocol.org/v1.0.1/specification/).

## G12 decision

Each queued message offers **Remove** and **Stop and send**. Ordinary queued messages are processed in submission order. Remove withdraws the selected message while it is still pending. Stop and send follows the [G11 cancellation and submission contract](#g11-decision). The Thread must keep the message visible as a queued item or as a journaled message throughout admission. Implementation is pending.

## G13 decision

Use a placeholder in the AgentTemplate system prompt for instructions composed dynamically by Guild. At runtime Guild automatically discovers and injects applicable Skills using the pre-experiment behavior. It also includes the Project's `AGENTS.md` when the Thread is bound to a Project. The composed instructions apply only to the current Turn. Verify that two concurrent Threads on different Projects receive their own instructions and that a Thread without a Project receives no Project instructions. See the [runtime ADR](../adr/0003-kagent-hosted-runtime.md#decision).

Implementation is pending. Skill install-on-use, publishing, and legacy Agent workspace browsing remain open.

## G14 decision

Automatically make current attachments available to the hosted Agent and keep earlier Thread attachments available for retrieval. Automatically deliver files the Agent produces for the Member to the Thread, including when the current message has no attachments. Preserve Thread access checks for file reads and delivery.

Support audio attachments. A2A can carry audio as raw bytes or a URL with an audio MIME type. Verify that the selected harness and model consume it before claiming native audio understanding. A harness without native audio input still needs ordinary file access to the attachment. See [A2A Part](https://a2a-protocol.org/v1.0.1/specification/). Implementation and end-to-end verification are pending.

## G15 decision

Project tools should mirror the local Agent tool workflows on the paired Machine. Provide `project_read`, `project_write`, `project_edit`, and `project_exec` as working names for remote read, write, targeted edit, and command execution. Project read uses the same behavior as local sandbox read, including file types and exact bytes, with file transfer or staging when needed. Project write mirrors local write, including binary transfer when applicable. Project edit mirrors local targeted file editing. Project exec runs commands using the bound Project and covers directory discovery. Keep the existing Machine access, Project scoping, and approval rules.

Implementation and the oldest supported paired-client version remain open.

## G16 decision

Render the context meter only after the Agent sends a valid occupancy report for the active Session through an optional A2A extension. Hide the meter when there is no valid report, including after compaction or Session replacement until a fresh reading arrives. See the [context occupancy contract](../adr/0004-thread-history-and-a2a-projection.md#context-occupancy). Implementation is pending.

## G17 decision

PostgreSQL is Guild's only database. Remove Guild's ClickHouse dependency across runtime, reporting, configuration, and deployment. The removal covers usage reports, persisted trace and Activity paths, Skill-read analytics, and Guild's bundled ClickHouse integration. Each affected feature needs an explicit replacement or retirement before removal. Independently operated data connectors are configured through `cmd/guild-gateway`.

**Bring back the Guild-hosted LLM Gateway inside `cmd/guild-gateway`** (running as a semi-independent Go process and separate pod set). `cmd/guild-gateway` owns upstream model routing, provider credentials, authoritative input/output token and dollar spend accounting in PostgreSQL, and spend/rate-limit enforcement. Guild's Usage UI reads those PostgreSQL aggregates. Count each request once and keep an unavailable measurement distinct from zero. The required budget dimensions and limit feedback remain open. Implementation is pending.

## G18 decision

**Build `cmd/guild-gateway` (inside the Guild Go server codebase, deployed as a separate pod set) to own both the Hosted LLM Gateway and the Integrations / Tool Gateway**, replacing Agent Gateway for tool provisioning and model routing while keeping Agent Gateway slim for kagent A2A/gRPC admission and Hindsight lifecycle gating:

- **Hosted LLM Gateway:** Serve OpenAI-compatible (`/v1/models`, `/v1/chat/completions`, `/v1/responses`) and Anthropic-compatible (`/v1/messages`) routes for kagent Harnesses, Guild helpers, and external OIDC/API-key clients, backed by PostgreSQL usage and spend accounting ([G17](#g17-decision)).
- **Tool & Integrations Gateway:** Serve both a **Direct OIDC MCP endpoint** (for external IDE/CLI clients, keeping the gateway semi-independent from Guild chat) and a **Substrate Actor MCP endpoint** (verifying `ActorJWT` via kagent `ResolveAgentIdentity` + `kagent_identity.session_owner`). Import vendor remote and self-hosted containerized definitions from `obot-platform/mcp-catalog` (excluding third-party cloud proxies). Own OAuth 2.1 (DCR + Static OAuth + PKCE), isolated encrypted org/personal credential storage, live tool discovery, per-tool curation, HITL approvals, and audit logging.
- **Control Center Admin Integrations UI (restored from `develop`):** Admins configure Integration instances, curate tools, assign IdP-Team audiences and **Team-required personal connection lists**, and inspect an **Effective Member-to-Tool Access** view showing which Member has access to which Tool (combining IdP-owned Teams/Roles with `cmd/guild-gateway` policies and personal connection status).
- **Work Member Connections & Onboarding UI (new):** Dedicated Member-facing UI focused on connecting personal accounts for the integrations dictated for their IdP Team(s), with a **first-run onboarding screen** and a **live WebSocket badge/counter notification** reminding Members of unconnected or expired required integrations.

The legacy TypeScript direct integration HTTP script API remains retired. Implementation is pending.

## G19 decision

Keep Guild product settings in Control Center, including the configured Agent for new Threads, the configured Agent for Routines, workspace branding, and the **restored Admin Integrations UI** (backed by `cmd/guild-gateway`, including Effective Member-to-Tool Access). Keep IdP-owned Teams and Roles read-only in Control Center. kagent owns execution Harness/AgentTemplate resources; slim Agent Gateway owns kagent admission and Hindsight lifecycle routing. Show Agent settings in Guild only when changing them updates the runtime behavior they describe.

Guild telemetry is always on. Remove the admin telemetry toggle. Org admins can edit the workspace name and logo in Control Center. Implementation is pending.

## 0.8.0 cleanup plan

| Workstream | Cleanup | Exit check |
|---|---|---|
| **Guild Gateway & Integration ownership (G01–G02, G17–G18)** | Replace the legacy TypeScript integration broker and Agent Gateway connector MCP YAML/CEL routes with the separate Go **`cmd/guild-gateway`** pod set (Hosted LLM Gateway + Tool/Integrations Gateway + Obot catalog importer minus cloud proxies). Restore Control Center Admin Integrations UI + Effective Member-to-Tool Access view; ship the new Work Member Connections & Onboarding UI with live WebSocket counter badge. Restore safe-tools-only Apps with Member readiness and owner per-Team simulation. Keep the retired legacy script API absent. | External OIDC clients and kagent Actors both discover and call permitted tools through `cmd/guild-gateway` (even with `cmd/guild-server` scaled to 0); `guild-server` holds zero provider/connector/OAuth secrets; Members complete onboarding OAuth and see live badge updates; Apps execute only safe read-only tools with accurate Team simulation. |
| **PostgreSQL-only Guild (G17)** | Move Guild token aggregates to PostgreSQL and account for every ClickHouse consumer before removing the client, stores, environment settings, health and bootstrap hooks, and chart resources. Replace or retire usage, trace, Activity, and Skill-read analytics paths explicitly. Keep external connectors independent of Guild storage. | Guild boots and runs without ClickHouse. Usage reads PostgreSQL and the supported Activity and telemetry paths work. Reconcile what historical reporting data needs preservation before removing any backing storage. |
| **Routines and coordinator (G07–G10)** | Move scheduling to Guild and eliminate native schedule creation, sign-in migration, and the reconciliation loop for Guild Routines after cutting over linked schedules. Move Routine management off legacy Agent routes onto Member ownership and Thread delivery. Remove the retired coordinator and worker execution and management paths. Preserve their history during migration and mark it for future cleanup. | Every active Guild Routine has one scheduler, results reach the delivery Thread, and no retired coordinator or worker starts. Existing history survives upgrade. |
| **Thread controls and historical runtime (G05, G11–G12, G16)** | Replace obsolete Steer behavior with Stop and send. Replace the no-op compact path with the recognized Harness capability. Switch live occupancy away from archived Pi entries. Inventory historical transcript and replay readers before deleting shared Pi storage code. Remove unused compatibility paths according to the shipped wire/API deprecation policy. | Hosted Threads use the new controls and valid Session reports. Legacy transcript access, reconnect, and Session restoration pass upgrade checks. |
| **Identity and settings (G04, G19)** | Remove legacy password sign-in and setup paths after verifying SSO bootstrap and admission. Remove the telemetry toggle and its write path. Reconcile old Agent settings that have no effect on the runtime. Keep workspace branding controls and the Guild LLM proxy contract. | A fresh install and upgraded installation can sign in through SSO and run work. Org admins can edit the workspace name and logo. Telemetry is active and the retained LLM proxy works. |

Verify dependencies from production entry points before removing modules. Run the local repository gates and rehearse both a fresh install and an in-place upgrade. Database, credential, and volume deletion need an explicit disposition after the upgrade checks.

## Release decision

See the [Go server implementation plan](guild-0.8-implementation-plan.md) for the ordered implementation milestones, compatibility requirements, and release gates.

Support both fresh installations and in-place upgrades. The operator chooses a low-activity window for an in-place cutover. A drained queue is not a cutover prerequisite. Rehearse the upgrade with representative existing state, including schedules, identity eligibility, and saved remote-image policy.

Ship the transition as a minor release. The target from the 0.7 line is `0.8.0`, using the normal master release workflow and a stable release PR titled `Release 0.8.0`.

See [the decision questionnaire](guild-regression-questionnaire.md) for the decisions needed to turn these findings into a release scope.
