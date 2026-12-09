# 003 Execution

Guild admits Member requests and projects results into Threads, Activity and Routine history. kagent executes hosted Turns and owns their runtime state.


The managed hosted Assistant uses a Guild-owned kagent AgentTemplate and Agent.
The installation supplies an existing Harness and ModelConfig as provisioning defaults. Guild attaches
its machine tools and hosted-file egress policy, and can bind an existing
organization MCP endpoint. kagent owns compilation and Session revision
pinning. The Agent and AgentTemplate hold the desired configuration. Guild provisions
the default Assistant if it is absent and applies admin edits to the Kubernetes
resources. Startup leaves existing resources in place. See [Harness authoring](../harnesses.md) for image builds and runtime capabilities.

Control Center lists Agents in the configured kagent namespace and identifies
Guild provisioning from the owned resource marker. The installation
administrator can provision another Agent using an installed Harness.
Guild edits only Guild-provisioned Agents and AgentTemplates; a Kubernetes
`ValidatingAdmissionPolicy` enforces that write boundary on Guild's
ServiceAccount. External Agents are read-only in Control Center and remain
available when ready unless an operator sets an availability label on the
resource.

## Admitting a Turn

A Member submits a message to their Thread. Guild validates the request, checks current Agent access and adopts an unbound Thread into the Member's personal Agent. Guild provisions the personal Agent without consulting the historical model catalog. A Member can select an Agent before execution. The configured mapping resolves the Guild Agent to a kagent Agent for a new Session. A Thread with a pinned kagent Session keeps its stored target while the Guild Agent still has a mapping and the Member can use it.

Guild persists the Member's request and its kagent target under a message ID. Submitting the same ID and request returns the existing admission. Reusing the ID with different request material fails. The Thread admits only one active hosted Turn.

A Thread opening its first kagent Session can pass a bounded excerpt of its previous Member and assistant text. Each subsequent Turn uses that Session's transcript. kagent performs model calls, tool loops and context management. Its ModelConfig routes model requests through agentgateway. The Turn request can omit the legacy model label. Guild records it in the idempotency material when supplied.

## Observing a Task

Guild sends an admitted message once through the shared Agent Gateway using the Member's fresh signed OIDC ID token (`Authorization: Bearer`). When a cached ID token is missing or nearing expiry, Guild refreshes it through the OIDC refresh token and requires reauthentication if the grant is refused. The Gateway verifies the ID token, strips it before forwarding so admission credentials never enter the sandbox or MCP traffic, and binds the kagent Session to the canonical issuer-qualified principal (`human|<issuer>|<sub>`). Guild leaves admission tokens out of Thread history and trace payloads. kagent assigns a Task and Session, and Guild records their identifiers with the Turn command. Guild copies generated and manually edited Thread titles to the linked kagent Session name through the same Gateway admission route.

Guild observes the Task and projects generation state, approval and question requests, terminal output and usage into the Thread and Run. A2A admission, recovery, approval and cancellation requests carry the same Run trace context. The member WebSocket carries live changes and snapshots. Guild assembles live A2A text by artifact ID and uses the Task snapshot to reconcile revisions and reconnects. Text associated with tool rounds is projected as commentary alongside the tool activity. The final answer uses the text artifacts after the last tool round. A2A artifacts can carry an explicit public reasoning summary. Guild projects that summary separately from answer text through the existing live thinking buffer and durable reasoning block. The terminal projection settles the Run once. When trace payload capture is enabled, Guild exports the committed Member message and final answer on the Run span. The kagent runtime exports model and tool payloads on their own spans. The hosted Thread sends the durable Guild input queue in the member-socket ThreadState frame and has no Guild compaction Task. Reported token counts come from kagent's Task usage. Hosted transcript events leave the model label empty when kagent supplies no provider model identity. Historical records preserve stored model labels and usage.

If Guild loses the admission response, it searches kagent Task history for the exact Member message ID under the same principal and restores the Task and Session link. On startup Guild reattaches to linked work and looks up admissions without a Task ID. It observes a known Task through interrupted connections and never resends the original model request. An admission with no recoverable Task becomes interrupted. A Member can withdraw a command before Guild claims it for kagent admission. Once claimed, Guild records a stop request and sends it to the linked kagent Task as soon as its identity is known.

Accepted Member sends are stored as Turn Commands. When a Thread is busy,
Guild keeps its accepted commands in arrival order and admits the next one
after the active Task settles. The ThreadState queue shows commands waiting
behind earlier Turns. Startup restores the queue from the command store.
Withdrawal can cancel a waiting command before it is admitted.

## Tools and approval

The kagent AgentTemplate declares the hosted tool servers and tool bindings. Control Center administrators can select tools on Guild-owned AgentTemplates using the kagent MCP server catalog and the configured Agent Gateway MCP endpoint. Guild applies the selection to the AgentTemplate. Control Center presents paired-machine capabilities under Guild tools and keeps their read and approval-gated bindings distinct in the AgentTemplate. Gateway authorization and tool approval still apply when the Agent calls a tool. Substrate runs the Agent's Actor. agentgateway routes external MCP and model traffic, resolving Actor identity through the shared Actor-to-principal resolver for shared organization and workspace tools. Guild serves only Guild-specific extensions: paired-machine tools and hosted Thread files, verified via kagent's Actor identity service and Guild's active Thread binding.

A native kagent approval pauses the Task. Guild projects the approval state to the Thread and delivers the decision to that Task. The paused call's placeholder is omitted from tool results so that the result of the resumed call appears against the original call. The connector checks the current Member, Agent and resource access. Where an exact-call approval is required, the connector consumes one receipt before dispatch. Unknown outcomes can leave external side effects, so Guild does not retry a dispatched tool invocation. Configured corporate tools use the shared approval service. Guild sends the verified Member, linked Actor Session and original tool call ID to that service, records the decision there, journals the accepted decision in the Thread, and resumes the existing Task. The Gateway claims the matching exact-call approval before dispatch. The Run trace records approval outcomes from the Thread journal. The shared gateway can request a dispatch decision from Guild. Guild verifies the Actor and checks current access before claiming the receipt for the exact namespaced tool and arguments. A successful decision supplies the authenticated Member identity to the gateway.

A paired Machine executes within the Thread's recorded Project binding. Guild checks current ownership and the binding captured at Turn admission. The Machine confines file paths to the Project root. Shell execution also uses the static execution policy. [004 Capabilities](004-capabilities.md) names the exposed Machine tools and limits.

Guild-provisioned Agents take the installation’s shared prompt from their
Guild-owned AgentTemplates. Guild appends fixed workspace and tool guidance
to the shared persona. Each managed turn carries the organization, member,
and the Project and Machine binding captured at admission in the A2A message.
An Agent is Guild-provisioned when its name is the
configured primary name or starts with that name followed by a hyphen, and its
`guild.dev/managed-agent` annotation equals its namespace and name joined by a
slash. The Control Center edits the shared prompt and reconciles the templates
referenced by Guild-provisioned Agents. The Agent detail shows the configured
system prompt, a placeholder view of the A2A message parts, and the separate
caller identity headers. Guild attaches guidance for files, retrieved memory,
and prior Thread history when those parts are present. Tool descriptions are
provided through the Agent’s tool bindings. External Agents keep their own
templates.

A kagent `ask_user` request pauses the same Task for one or more
questions. Guild delivers the questions and the first recorded answer through
the Thread journal on the member WebSocket. Questions accept free text,
one choice, or several choices. The Member can answer any subset. Guild preserves the request order
and tells kagent which questions the Member skipped. A pending question replaces the Thread composer until the
Member answers it or dismisses it by stopping the Run. Guild correlates the answer with the paused Task and
Session and relays it through the kagent HITL extension. Requests propagated
from a child Agent show the child's name, and the response resumes the
parent Task with the child request's identifiers.

## Routines

kagent owns recurring schedules and their executions. Guild creates a recurring Routine through kagent under the Member’s principal and uses the accepted schedule ID for the Routine projection. The creator edits or pauses a linked schedule through Guild, which submits the change to kagent with the current schedule etag. Guild stores the delivery setting. The creator triggers and deletes a linked schedule through kagent. Deleted schedules leave the active Routine list and retain their Run history. Guild checks the creator and Agent access and projects the native settings, pause status and next execution time over the member WebSocket.

Guild imports a terminal execution once under its upstream execution ID. It records the Run and occurrence. Successful nonempty output reaches the Routine feed or a new Thread according to the delivery setting. Failures remain in Run history. In-progress native scheduled executions and their approvals remain in kagent.

For a linked Routine, a manual trigger returns a queued Run keyed by the native execution ID. Guild projects the terminal execution and its delivery under that same identity. Historical unlinked Routines remain available for history and settings. Manual execution requires a linked kagent schedule.

## Memory and files

A hosted Agent can opt into lifecycle hooks through a compatible Harness
declaring `lifecycle.agent.dev/hooks: v1` and `KAGENT_LIFECYCLE_MCP`. The
first-prompt hook recalls relevant memory through the Hindsight lifecycle MCP
endpoint on agentgateway. The successful-turn hook runs in `Cleanup` after the
kagent task store commits the completed task state and submits bounded excerpts
of the user input and final output for retention. The shared Actor-to-principal
resolver verifies the Actor, its canonical Session owner, and task completion
in kagent's database, and Hindsight scopes the bank by canonical principal.
Direct Hindsight MCP access uses its own policy and does not require lifecycle
hooks. Hindsight owns memory extraction, indexing, storage and recall.

A paired Project's working files stay on its Machine. Attachments are stored as Guild objects and accessed under their Thread's authorization. An embedded binary resource in a successful Organization MCP tool result is staged as a Thread attachment, and the kagent Actor fetches it from a direct gateway URL. The Actor sends the file response’s `Authorization: actor` placeholder. Stock Substrate egress replaces it with the Actor JWT, and Guild checks the active Thread before serving the file. An Actor can upload output to the same gateway using its Turn upload URL. Guild reads a prefix of each document and caps the total text appended to an arriving message and sends PNG, JPEG, WebP and GIF attachments as kagent file parts, up to 8 MiB of image bytes per Turn.
