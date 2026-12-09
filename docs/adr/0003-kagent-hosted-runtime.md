---
status: accepted
---

# Delegate hosted execution and scheduling to kagent

Use kagent for hosted Agent execution and Agent Substrate for Actor placement and isolation. Guild owns product admission, access, and delivery. kagent owns the model and tool loop, Session and Task state, checkpoints, and scheduling within its runtime guarantees. A second execution engine in Guild would create two recovery authorities for the same work.

## Decision

- Guild provisions its primary kagent AgentTemplate and Agent from the saved Control Center prompt and an existing platform Harness. The Guild chart installs its own machine and file bindings and can register the company MCP URL. Platform-managed Agents, Harnesses and gateway connector policies remain independently managed.
- For new Threads in default mode, use the specific kagent Agent selected by an administrator in Guild settings. Members have no Agent picker in default mode. Guild may support driving different Agents in a future mode. Pin the execution target to the Thread's upstream Session. Agent templates declare model and tool bindings, a Harness selects the runtime, and Substrate runs the Session's Actor. Route model calls through Agent Gateway from the kagent ModelConfig.
- Persist a Guild Turn command with its Member and message ID. Admit at most one active hosted Turn per Thread. Link the returned Task and Session to that command. Look up uncertain admissions by the original message ID and principal before treating them as interrupted. Reattach to known Tasks and persist stop requests across delayed admission and restart. Tool execution with an uncertain outcome requires outcome reconciliation before a fresh dispatch.
- A Routine belongs to a Member and delivers to a Guild Thread. Guild owns Routine management, access, Thread delivery, and Activity. Guild settings specify the kagent Agent that executes Routines separately from the Agent for new user Threads. Create, edit, pause, trigger, and delete the native schedule through kagent. Project terminal occurrences once by upstream execution ID. If the configured Routine Agent is missing, report a configuration error and preserve the Routine, its delivery Thread, and run history. Preserve historical unlinked Routines as readable records.
- Routine runs are unattended. When the judge denies an action or the runtime would ask a Member to approve it, return a denial to the runtime. Member approval requests and approval waits are unavailable during Routine execution.
- Keep each member or workload's identity explicit at the boundaries. A Substrate Actor credential identifies execution. Guild derives Member authority for its product, while gateway policy governs direct connector execution.

## Verification and current scope

The default Guild Assistant and mapped Agents execute through kagent. Hosted deployments run delayed admission, live cancellation, restart reattachment, and linked native Routine creation, updates, trigger, and terminal delivery through kagent. Existing cron Routines migrate in place on OIDC login or explicit request while retaining run history and delivery settings. Recovery behavior depends on kagent's supported Task and checkpoint lifecycle.

This decision governs hosted execution and supersedes the persistent Guild coordinator execution and scheduling design in [ADR 0001](0001-coordinator-worker-harness.md) for hosted deployments. See [execution](../domain/003-execution.md).

The default Agent setting and removal of the default-mode Member picker are accepted decisions pending implementation. Member-owned Routines, Thread-linked delivery, the configured Routine execution Agent, and automatic denial of Routine approval requests are also pending implementation. See [Thread and Session continuity](0004-thread-history-and-a2a-projection.md) for how a missing Session is handled.
