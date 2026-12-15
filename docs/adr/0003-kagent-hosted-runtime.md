---
status: superseded
---

# Delegate hosted execution to kagent

> **Status: Superseded by the v0.9 architecture** ([docs/v0.9/00-architecture-overview.md](../v0.9/00-architecture-overview.md)). This record is historical.

Use kagent for hosted Agent execution and Agent Substrate for Actor placement and isolation. Guild owns product admission, access, and delivery. kagent owns the model and tool loop, Session and Task state, and checkpoints within its runtime guarantees. Guild owns scheduling for Guild Routines. A second execution engine in Guild would create two recovery authorities for the same work.

## Decision

- Guild provisions its primary kagent AgentTemplate and Agent from the saved Control Center prompt and an existing platform Harness. The Guild chart installs its own machine and file bindings and can register the company MCP URL. Platform-managed Agents, Harnesses and gateway connector policies remain independently managed.
- For new Threads in default mode, use the specific kagent Agent selected by an administrator in Guild settings. Members have no Agent picker in default mode. Guild may support driving different Agents in a future mode. Pin the execution target to the Thread's upstream Session. Agent templates declare model and tool bindings, a Harness selects the runtime, and Substrate runs the Session's Actor. Route model calls through Agent Gateway from the kagent ModelConfig.
- The AgentTemplate system prompt contains a placeholder for Guild instructions. Guild assembles that content for each Turn using its current Member and Project context, then supplies it through the harness system-instruction path. Restore automatic discovery and injection of applicable Skills using the pre-experiment behavior. For Project-bound Threads, automatically include the Project's `AGENTS.md`. Keep the substitution scoped to that Turn so shared AgentTemplates and concurrent Sessions do not inherit another Thread's instructions. This decision is pending implementation and validation of the harness input path.
- Persist a Guild Turn command with its Member and message ID. Admit at most one active hosted Turn per Thread. Link the returned Task and Session to that command. Look up uncertain admissions by the original message ID and principal before treating them as interrupted. Reattach to known Tasks and persist stop requests across delayed admission and restart. Tool execution with an uncertain outcome requires outcome reconciliation before a fresh dispatch.
- A Routine belongs to a Member and delivers to a Guild Thread. Guild owns Routine management, access, Thread delivery, and Activity. Guild settings specify the kagent Agent that executes Routines separately from the Agent for new user Threads. Persist Guild Routine schedules and their occurrence state in Guild. When a Routine is due, claim its occurrence durably and submit a Task to the configured kagent Agent through the hosted execution path. Use the occurrence identity to reconcile or deduplicate dispatch after failures. Guild records terminal outcomes and controls whether another occurrence can be dispatched. If the configured Routine Agent is missing, report a configuration error and preserve the Routine, its delivery Thread, and run history. Preserve historical unlinked Routines as readable records.
- Routine runs are unattended. When the judge denies an action or the runtime would ask a Member to approve it, return a denial to the runtime. Member approval requests and approval waits are unavailable during Routine execution.
- Keep each member or workload's identity explicit at the boundaries. A Substrate Actor credential identifies execution. Guild derives Member authority for its product, while gateway policy governs direct connector execution.

## Verification and current scope

The default Guild Assistant and mapped Agents execute through kagent. Hosted deployments run delayed admission, live cancellation, restart reattachment, and linked native Routine creation, updates, trigger, and terminal delivery through kagent. Existing cron Routines migrate in place on OIDC login or explicit request while retaining run history and delivery settings. Recovery behavior depends on kagent's supported Task and checkpoint lifecycle.

This decision governs hosted execution and supersedes the persistent Guild coordinator execution and scheduling design in [ADR 0001](0001-coordinator-worker-harness.md) for hosted deployments. See [execution](../domain/003-execution.md).

The default Agent setting and removal of the default-mode Member picker are accepted decisions pending implementation. Member-owned Routines, Thread-linked delivery, the configured Routine execution Agent, Guild-owned scheduling, and automatic denial of Routine approval requests are also pending implementation. Already-linked native schedules need a cutover that prevents duplicate dispatch and retains run history. See [Thread and Session continuity](0004-thread-history-and-a2a-projection.md) for how a missing Session is handled.
