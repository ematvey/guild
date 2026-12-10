# 003 Execution

Guild admits Member requests and Routine occurrences, manages durable queues and schedules in PostgreSQL, and projects execution results into Threads (`chats`), Runs (`agent_runs` keyed by `org_id`, `chat_id`, and `kagent_agent`), Activity, and Routine history. kagent executes hosted Turns and owns their runtime Sessions.

## Target Agents and Managed Provisioning

Control Center configures two separate kagent Agent targets for the organization:

- **Thread target Agent:** the default kagent Agent used for new Member Threads (falling back to `GUILD_KAGENT_PERSONAL_AGENT` when unset). In default mode, Members start Threads directly without an Agent picker.
- **Routine target Agent:** the kagent Agent used to execute scheduled and manual Routine occurrences, configured independently from the Thread target Agent.

The managed hosted Assistant uses a Guild-owned kagent `AgentTemplate` and `Agent`. The installation supplies an existing `Harness` and `ModelConfig` as provisioning defaults. When `managedAgent.gateway` is configured, Guild attaches its managed MCP servers (`machine-tools`, `machine-tools-write`, `guild-tools`, `personal-mcp`), its `hosted-files` `EgressPolicy`, and any configured organization MCP endpoint. kagent owns compilation and Session revision pinning. Guild provisions the primary managed Assistant if absent and applies Control Center edits only to Guild-provisioned resources (names matching `<release>-managed` or `<release>-managed-*` with a matching `guild.dev/managed-agent` annotation), enforced by a Kubernetes `ValidatingAdmissionPolicy`. External kagent Agents appear read-only in Control Center. See [Harness authoring](../harnesses.md) for image builds and runtime extension contracts.

## Admitting a Turn and Queue Control

A Member submits a message to a Thread via `POST /api/v1/threads/:id/turns`. Guild validates ownership and persists a durable `TurnCommand` in PostgreSQL under an idempotent message ID. Submitting the same ID and request material returns the existing admission; reusing the ID with different material fails. Only one hosted Turn runs at a time per Thread.

When a Thread is busy:

- **Queue (`send_mode: "queue"`):** Accepted messages stay visible in FIFO arrival order in `thread_state.queue` across admission. As each active Task settles, Guild admits the next queued command automatically. Server startup restores pending queues from PostgreSQL.
- **Remove (`DELETE /api/v1/threads/:id/pending/:messageId`):** Withdraws a waiting queued input before placement.
- **Stop and send (`send_mode: "stop_and_send"` or `POST /api/v1/threads/:id/pending/:messageId/stop-and-send`):** Cancels the active kagent Task, awaits terminal settlement, and submits the selected input once in the same kagent Session.

## Per-Turn Dynamic System Instructions (`{{GUILD_INSTRUCTIONS}}`)

On each Turn admission, Guild dynamically assembles per-Turn system instructions without mutating shared `AgentTemplate` state:

- **Generated UI guidance:** When Generated UI is enabled, Guild injects OpenUI fence grammar and component guidance automatically.
- **Automatic Skills discovery and injection:** Guild includes relevant Skills guidance and the Member's installed/available Skill catalog context.
- **Project `AGENTS.md`:** When the Thread is bound to a paired-Machine Project, Guild reads and attaches the Project's `AGENTS.md` instructions alongside the captured Project and Machine binding.

Guild passes these instructions in A2A `Message.Metadata` under `https://guild.dev/extensions/turn-instructions/v1`. Compatible Harnesses substitute `{{GUILD_INSTRUCTIONS}}` in the `AgentTemplate` system prompt strictly within that Turn's invocation context (and strip the placeholder when empty so the literal token never reaches the model). Dynamic instructions are never injected as user messages.

## Observing a Task, Session Restoration, and Thread History Tools

Guild sends each admitted message once through the shared Agent Gateway using the Member's fresh signed OIDC ID token (`Authorization: Bearer`). When a cached ID token is missing or nearing expiry, Guild refreshes it via Keycloak under a single-flight lock and requires reauthentication if refused. The Gateway verifies the ID token, strips it before forwarding so admission credentials never enter the sandbox or MCP traffic, and binds the kagent Session to the canonical issuer-qualified principal (`human|<issuer>|<sub>`). Guild synchronizes generated and manually edited Thread titles to the linked kagent Session.

Guild observes the Task stream over A2A SSE and reconciles against the kagent Task snapshot on reconnects and server restarts:

- Live runtime phase transitions (`starting`, `recalling_memory`, `working`) stream from Task admission and A2A `TaskStatusUpdateEvent` metadata (`guild.dev/phase`) into `live_frame` and `thread_state`.
- Live text artifacts are assembled by artifact ID; pre-tool commentary and thinking persist as separate durable step `assistant_message` events ordered before each tool round so only the post-tool answer becomes the final visible reply.
- Harnesses labeled `guild.dev/thinking: "true"` and implementing `https://guild.dev/extensions/thinking/v1` emit streaming thinking parts that project separately through live `thinking_delta` frames and durable `reasoning` blocks; Harnesses without that label suppress thinking projection.
- Context occupancy metadata (`https://guild.dev/extensions/context-occupancy/v1`) reports the active Session's last-request `occupied_tokens` and `context_limit`, driving the Thread context meter and clearing on compaction or Session replacement.
- Reported Task token usage (`https://kagent.dev/extensions/usage/v1`) persists directly in PostgreSQL for Usage and Activity reporting.
- If Guild loses an admission response, startup recovery searches kagent Task history for the exact Member message ID under the same principal and reattaches rather than resending the model request.

**Session restoration and history access:** When a Thread's linked kagent Session is missing or replaced, Guild opens a fresh kagent Session and records one durable `"Session was restored from transcript"` event in `thread_events`. Agents access complete durable Thread history across Session boundaries using the `thread_history` and `thread_search` tools served on `/api/v1/internal/guild-tools`.

## Verified Manual Compaction

Manual compaction (`POST /api/v1/threads/:id/compact`) is available (`compaction_available: true` in `thread_state`) only when the active Session's kagent `Harness` carries a recognized `guild.dev/compaction-command` annotation (for example, `"/compact"`).

On request, Guild revalidates the Harness annotation on the server, sends the literal configured command unchanged in the same kagent Session with `https://guild.dev/extensions/manual-compaction/v1` metadata (skipping normal prompt enrichment), and awaits the terminal Task outcome. Guild persists a durable Thread compaction event and resets context occupancy only when the runtime confirms `compacted: true`.

## Tools, Paired-Machine Projects, and Approvals

Hosted Actors reach Guild extensions through Agent Gateway internal routes, each authenticated with dedicated Substrate Actor JWT audiences verified via kagent's `AgentIdentityService`:

- **Paired-Machine Project tools (`/api/v1/internal/machine-tools`):** Exposes `project_status`, `project_read`, `project_write`, `project_edit`, and `project_exec` scoped strictly to the bound Project root on the Thread owner's paired Machine:
  - `project_read` supports paged text reads and exact-byte/binary reads (`fs.read_raw_v1`), rejecting symlinks that escape the Project root.
  - `project_write` supports UTF-8 and binary transfer (staging binary payloads as Thread tool artifacts fetched by the Machine via `fs.fetch_v1`) and requires an exact-call approval claim.
  - `project_edit` applies targeted edits inside the Project root and requires an exact-call approval claim.
  - `project_exec` executes commands in the Project working directory when `GUILD_ALLOW_SHELL_TOOLS=1`, passing the static policy in `server/assets/exec_policy_base.rules` and claiming an exact-call approval before dispatch.
- **Guild Actor tools (`/api/v1/internal/guild-tools`):** Exposes `thread_history`, `thread_search`, App tools (`list_apps`, `read_app`, `publish_app`, `set_app_access`, `call_app`), and Skill tools (`read_skill`, search, install, `push_skill`).
- **Member-filtered personal MCP (`/api/v1/internal/personal-mcp`):** Aggregates only the active Thread owner's enabled personal MCP connections.
- **Hosted Thread files (`/api/v1/internal/hosted-files`):** Lists current and earlier Thread files, streams original attachment bytes, and accepts Agent output uploads even on file-less turns.

Interactive approvals and `ask_user` questions pause the active kagent Task through kagent's HITL extension (`https://kagent.dev/extensions/hitl/v1`). Guild journals the Member's approval decision or question answers in the Thread and resumes the same Task.

## Routines

Routines are Member-owned recurring cron schedules managed through `/api/v1/routines` (`create`, `view`, `edit`, `pause`, `resume`, `run now`, `delete`). Each Routine stores its owner, prompt, cron expression, timezone, paused state, consecutive failure count, and linked delivery Thread in PostgreSQL.

Guild's durable Routine scheduler claims due occurrences in PostgreSQL using `FOR UPDATE SKIP LOCKED` and dispatches each occurrence once under a stable occurrence ID to the Control Center's configured Routine kagent Agent, acting for the Routine's owner:

- **Delivery:** Successful output delivers directly to the Routine's linked Guild Thread (or a new Thread when configured) and records a Run and Occurrence in PostgreSQL.
- **Unattended approval handling:** Any approval-required tool call during a Routine run is automatically denied and the denial is returned to the runtime.
- **Failure notice and auto-pause:** A terminal failure records the failed Run and posts one failure notice in the delivery Thread. Three consecutive failed scheduled runs automatically pause the Routine until the Member resumes it.
- **Manual execution:** `POST /api/v1/routines/:id/run` creates an immediate occurrence using the same execution and delivery pipeline.

## Memory and Files

A hosted Agent can opt into lifecycle hooks through a compatible Harness declaring `lifecycle.agent.dev/hooks: v1` and `KAGENT_LIFECYCLE_MCP`. The first-prompt hook recalls relevant memory through Hindsight on Agent Gateway, and the successful-turn hook runs after kagent commits the completed Task to retain bounded excerpts under the canonical principal bank.

A paired Project's working files stay on its Machine. Thread attachments (documents, images, and audio MIME types up to 64 MiB) live in S3-compatible object storage under Thread authorization. Hosted Threads supply current-turn attachments automatically, keep earlier Thread files accessible via `/api/v1/internal/hosted-files`, and provide an upload URL so Agents can deliver output files on any turn, including turns with no input files.
