# Guild agent platform evaluation

This evaluation records the alternatives and sizing baseline. The
[architecture decision index](adr/README.md) records the accepted deployment
architecture, deployed evidence, and corporate MCP cutover gates.

**Earlier recommendation.** Use standalone agentgateway first if Guild needs provider failover, shared network policy, or standardized model telemetry. Evaluate Agent Substrate as a replacement for the server-side sandbox runner when distributed execution or idle sandbox density warrants Kubernetes. Use kagent for a catalog of operator-managed specialist workers if there is demand for that catalog. Keep the Guild harness for interactive chats and the personal Assistant.

The products work at different boundaries. Agent Substrate schedules and isolates compute. kagent v1 supplies an agent and session control plane on Agent Substrate. agentgateway proxies model, MCP, and A2A traffic and can run in the existing Compose stack. Adopting all three is optional. [Agent Substrate](https://github.com/agent-substrate/substrate), [kagent architecture](https://kagent.dev/docs/kagent/latest/about/architecture/kagent/), [agentgateway standalone](https://agentgateway.dev/docs/standalone/latest/)

## Effort and benefit

| Scope | Guild SLOC added | Guild SLOC deleted | Expected benefit and main cost |
| --- | ---: | ---: | --- |
| agentgateway upstream of selected model routes, under Compose | 300–750 | 0–150 | **High benefit per unit of effort** if failover or shared telemetry matters. Guild keeps its public gateway and adds a network hop. |
| agentgateway as the standard model data plane, with Guild API/accounting compatibility | 1,400–3,500 | 850–1,900 | **Medium incremental benefit.** Centralizes upstream routing, credentials and resiliency. Requires config reconciliation and streaming/accounting parity. |
| agentgateway for operator-managed MCP connectors, incremental to model routing | 350–950 | 0–180 | **Medium** if several tools need common network auth or federation. Guild still carries approval, user identity and dynamic connectors. |
| Agent Substrate only, replace the Docker sandbox runner | 1,500–3,100 | 1,050–1,950 | **Medium with one host, potentially high at scale.** Warm capacity, pooled scheduling, optional microVMs, and less host-local runner maintenance. Adds Kubernetes, storage and on-call burden. |
| Agent Substrate also hosts existing Guild turn workers, incremental to sandbox migration | 1,000–2,400 | 400–900 | **Conditional.** Lets turn execution scale independently of the server. Adds cross-process streaming, recovery and credential scope work. |
| kagent for configured specialist workers, with Guild thread UX | 1,200–2,800 | 0–250 | **Medium** if operators need GitOps, revision pinning, or cross-product agent discovery. A second control plane and a task adapter are required. |
| kagent BYO for main Guild turn execution, retaining pi-durable and product semantics | 2,700–5,800 | 500–1,400 | **Low vs direct Substrate** for Guild alone. Gains standard session lifecycle and A2A interoperability. The existing harness survives and needs a broader adapter. |
| kagent built-in harness replaces pi-durable for main chats, targeting product parity | 6,000–13,000 | 3,000–7,000 | **Low or negative for current Guild.** Could retire some loop and journal plumbing, while requiring substantial reconstruction of Guild-specific behavior. Parity is unproven and could require upstream changes or a fork. |

Ranges are pre-implementation estimates. They cover Guild-owned code, SQL, deployment configuration and tests for each named scope, excluding generated files, dependencies, upstream code, and a general-purpose Kubernetes conversion of the rest of Guild. A replacement line counts on both sides. Rows describe alternatives except where explicitly incremental. kagent already depends on Substrate, but its session Actors do not by themselves replace Guild's shared workspace runner. The estimates include the deploy wiring needed for the named component and assume the Kubernetes cluster already exists. A Compose-first setup can keep Guild and its data services where they are during a Kubernetes pilot. No performance, cloud-cost, or live-compatibility benchmark was run.

## Baseline evaluated (historical snapshot)

At the baseline commit (`bbd04378`, listed in the sizing table below), Guild owned:

- **Model traffic.** The cloud harness registered an org-specific loopback provider. Guild exposed OpenAI-compatible and Anthropic endpoints, resolved org models and keys, enforced monthly USD quotas, hydrated media references, adapted streams, and wrote usage and traces.
- **Tool execution.** Guild's executor selected an agent workspace sandbox, a plain-chat sandbox, or a paired member machine. Substrate actor workers created gVisor sandboxes, agent workspace containers served multiple threads with a shared volume, and the Guild harness owned CodeMode, approval classification, and remote machine routing.
- **Conversation state.** pi-durable and Guild's PostgreSQL-backed storage drove the turn loop, queued/steered submissions, replay, and projections. Guild's runs, thread hierarchy, approvals, schedules, machine links, and member WebSocket were product contracts. [Execution domain](domain/003-execution.md), [repo live-state contract](../AGENTS.md)

## agentgateway

**Recommended scope.** Insert it between Guild's existing dispatch/provider adapter and a few upstream models. Guild remains the authority for model aliases, per-org routes and credential admission, monthly USD quotas, member/thread attribution and trace IDs. The first iteration can use a static route or narrow opt-in mapping, leaving existing upstreams available for rollback. Keep the current public OpenAI and Anthropic endpoint behaviors, including streamed errors and terminal events. The lowest estimate assumes deploy/config plus focused tests.

The larger option moves upstream credential handling, routing and protocol translation into agentgateway, while retaining a Guild compatibility and accounting layer. A Guild route update currently writes to Guild's database. For day-two parity, propagate desired config to the gateway, verify the effective revision, and define how a rejected update, disabled route or rotated secret affects admission. Reconcile organization and provider identity in telemetry, especially when routes fail over. Agentgateway has native model formats, traffic policy, OTel and local or distributed rate limits. Local counters are replica-local and ephemeral. Standalone also offers per-key cost limits with response-time charging. Guild's existing quota and billing behavior needs an explicit parity check before moving authority. [Introduction](https://agentgateway.dev/docs/standalone/latest/documentation/about/introduction/), [config updates](https://agentgateway.dev/docs/standalone/latest/documentation/setup/update/), [rate limits](https://agentgateway.dev/docs/standalone/latest/documentation/configuration/resiliency/rate-limits/), [cost controls](https://agentgateway.dev/docs/standalone/latest/documentation/llm/cost-controls/budget-limits/)

MCP federation is an independent option for a controlled set of shared connectors. Guild can keep its connector names and tool classification above that boundary. Personal MCP connections use encrypted credentials re-resolved at invocation, with current availability checked; Guild also applies its own interactive approval rules. Preserve per-member authentication and revocation, tool naming, and call policy across a proxy. Leave automatic retries off for side-effecting tools, and verify behavior when an upstream stream fails after output has begun. [MCP authentication](https://agentgateway.dev/docs/standalone/latest/documentation/configuration/security/mcp-authn/), [retry policy](https://agentgateway.dev/docs/standalone/latest/documentation/configuration/resiliency/retries/)

Sizing for standard model-plane adoption assumes about 450–1,100 lines for config and identity projection, 450–1,100 for compatibility and accounting adapters, and 500–1,300 for tests and rollout wiring. Most deletions come from provider adapters and duplicated upstream normalization. Upstream translation and SSE support still need representative tests for tool-call deltas and IDs, usage/cache fields, media, custom OpenAI-compatible models, cancellation and errors. The meaningful comparison is latency to first token, failover success, and audit parity against a direct Guild route.

## Agent Substrate

**Recommended scope.** Target Guild's existing sandbox interface. Use a small authenticated bridge to provision and address Actors, retain the sandbox-side tool/file service initially, and preserve a stable sandbox identity per agent workspace. A plain chat can use a separate Actor. Preserve the existing shared workspace topology or design a dedicated file service before migrating agent workspaces. Guild also needs file reads and downloads while an Actor sleeps. Substrate lists external CSI volumes as a preview feature with Actor-specific provisioning and lifetime. Validate an independent shared workspace path before cutover. [CSI volumes](https://ate.dev/docs/guides/csi-volumes/) A first pilot with plain chats isolates the runner change from shared-agent workspace migration.

Substrate provisions Workers ahead of demand, schedules Actors onto them, and can suspend idle Actors and restore durable data from snapshots. On resume it starts fresh containers with restored durable data. In-flight tool subprocesses and turn continuations need Guild-level cancellation, recovery and idempotency. Guild already has gVisor isolation. The incremental security opportunity is removing the Guild runner's Docker socket dependency and optionally adding microVM isolation; authorization, workspace boundaries, identity-scoped access, egress policy and exec approval still need equivalent enforcement. Snapshot storage adds data retention, access, lifecycle and backup concerns. Substrate Worker pods themselves require elevated privileges, and the microVM class needs KVM-capable nodes. [Substrate API guide](https://ate.dev/docs/reference/api-guide/), [security model](https://ate.dev/docs/security/security/) [Substrate repository](https://github.com/agent-substrate/substrate), [Substrate architecture](https://www.kagent.dev/docs/kagent/latest/about/architecture/agent-substrate/)

About 550–1,050 lines are for Actor lifecycle and transport, 450–1,000 for workspace, egress and deployment wiring, and 500–1,050 for migration and tests. The most concrete deletion is the 820-line runner plus parts of its client, Compose plumbing and tests. The sandbox-side environment and file/exec contracts account for much of the rest of the 1,760-line sandbox directory and are retained in this estimate.

Hosting the existing Guild turn workers is a second decision. The `TurnBackend` seam can remote the current loop while preserving Guild's source of truth. Fork IPC must become a network protocol for commands, stream events, and paired-machine dispatch. Single ownership and stale-worker fencing need to survive cluster placement, crashes and retries. A scoped Actor should receive only the task and credentials it needs. The roughly 867-line worker package is the upper bound on direct supervisor/IPC removal, with helpers potentially reused. Benchmark cold and resumed first-tool latency, idle memory and storage, workspace visibility across concurrent threads, and outcome reconciliation when an Actor dies mid-tool.

## kagent

**Recommended scope.** Register a small operator-managed specialist catalog. When Guild delegates work, bind an existing Guild child thread and run to a kagent session/task, stream results through Guild's event path, map cancellation to both systems, and retain Guild's parent wakeups and audit history. This fits predefined team/org specialists while Guild can keep dynamic workers and the personal Assistant's persistent inbox in its own harness. Approximately 350–750 lines cover task/session mapping and persistence, 450–1,050 cover streaming, identity, cancellation and policy, and 400–1,000 cover configuration and failure-path tests.

kagent compiles agent definitions into immutable revisions and ties each session to one revision and one Substrate Actor. This gives operators versioned GitOps, an agent catalog and standard A2A access. Guild agents and turns also have per-member context, per-turn model and tool policy, and account-scoped resources. Keep Guild thread admission and team/org access authoritative, and delegate only the scoped work. Keep Guild routines for persistent feed and continuation semantics. kagent's scheduled run creates a fresh session; it fits fixed prompts with independent results. kagent also separates cluster RBAC from runtime API authorization. [Core concepts](https://kagent.dev/docs/kagent/latest/about/core-concepts/), [scheduled runs](https://www.kagent.dev/docs/kagent/latest/agents/scheduled-runs/), [kagent architecture](https://kagent.dev/docs/kagent/latest/about/architecture/kagent/)

For main-chat hosting, BYO packages Guild's existing harness as a digest-pinned image implementing kagent's A2A gRPC contract. Guild must translate task state, streaming, and cancellation while preserving request IDs, queue/steer/withdraw/compact behavior, child results and recovery. The Guild journal can remain authoritative, but then kagent adds a parallel session/task lifecycle that has to be reconciled. The built-in kagent harness goes further by owning model/tool iteration and session state. Guild would need to rebuild or explicitly change approvals and their replay guarantees, dynamic CodeMode/tool discovery, mid-turn steering, compaction and event projection, attachments, and scoped machine execution. kagent exposes A2A cancellation and human-input handling, but those primitives alone do not match Guild's approval cards or nested Stop behavior. Guild's member WebSocket and persisted thread identity still need full adapters. [BYO contract](https://kagent.dev/docs/kagent/latest/agents/bring-your-own-agent/), [A2A example](https://kagent.dev/docs/kagent/latest/examples/a2a-agents/), [human input](https://www.kagent.dev/docs/kagent/latest/agents/human-in-the-loop/), [Guild execution contract](domain/003-execution.md)

The broad estimate assumes 1,400–2,800 lines for state migration and thread/event translation, 2,000–4,600 for tool/policy/interaction parity, 1,100–2,500 for runtime and deployment integrations, and 1,500–3,100 for tests and cutover logic. Removal assumes selected harness, chat, storage and worker code can retire after existing histories, active turns and clients transition. A revised product that accepts fixed revisions and A2A session behavior could cost less, at the expense of explicitly changing those interaction contracts. For version planning, the kagent v1.0.1 source pins Substrate v1.0.0, and the 1.0.x support table lists Kubernetes 1.35 for CI. Direct Substrate has a separate v1.0.1 release. Treat the kagent/Substrate pair as one upgrade unit. [kagent dependency pin](https://raw.githubusercontent.com/kagent-dev/kagent/v1.0.1/go/go.mod), [Substrate release](https://github.com/agent-substrate/substrate/releases/tag/v1.0.1) [Upstream version matrix](https://www.kagent.dev/docs/kagent/latest/reference/versions/)

## Sizing baseline

Source inspected on Guild `develop` at `bbd04378bddda670f72c3a1f97c35989a377beae`. These are physical nonblank, non-comment line counts of tracked files, using a simple filter for leading line comments and block comments. They show the size of the affected code surface.

| Guild source group | Existing SLOC |
| --- | ---: |
| Sandbox package, including runner | 1,760 |
| Runner subset | 820 |
| Sandbox tests | 835 |
| Worker package | 867 |
| Harness package | 5,545 |
| Chat package | 2,019 |
| Agents package | 7,827 |
| Postgres journal storage package | 1,993 |
| Provider adapters and SSE helpers | 749 |
| Gateway dispatch, usage and traces in llm-gateway.ts | 374 |
| OpenAI, Anthropic and gateway HTTP handlers | 1,164 |
| Gateway route store and usage module | 448 |
| Gateway, golden and provider-header tests | 642 |
| MCP transport, header/URL helpers, org and user MCP glue | 792 |

The most valuable proof depends on the desired result. For model reliability, use a single opt-in gateway route and compare streams, latency, usage and failover. For distributed sandbox capacity, first establish current idle sandbox count and concurrent demand, then compare resume and workspace behavior on a plain-chat Actor. For agent interoperability, establish one specialist child thread end to end, including reconnect, Stop, approval boundaries and correct parent delivery. These exercises support separate adoption decisions.
