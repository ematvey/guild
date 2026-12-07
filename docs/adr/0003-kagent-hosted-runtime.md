---
status: accepted
---

# Delegate hosted execution and scheduling to kagent

Use kagent for hosted Agent execution and Agent Substrate for Actor placement and isolation. Guild owns product admission, access, and delivery. kagent owns the model and tool loop, Session and Task state, checkpoints, and scheduling within its runtime guarantees. A second execution engine in Guild would create two recovery authorities for the same work.

## Decision

- Guild provisions its primary kagent AgentTemplate and Agent from the saved Control Center prompt and an existing platform Harness. The Guild chart installs its own machine and file bindings and can register the company MCP URL. Platform-managed Agents, Harnesses and gateway connector policies remain independently managed.
- Resolve the selected Guild Agent to its kagent Agent at admission. Pin that target to the Thread's upstream Session. Agent templates declare model and tool bindings, a Harness selects the runtime, and Substrate runs the Session's Actor. Route model calls through Agent Gateway from the kagent ModelConfig.
- Persist a Guild Turn command with its Member and message ID. Admit at most one active hosted Turn per Thread. Link the returned Task and Session to that command. Look up uncertain admissions by the original message ID and principal before treating them as interrupted. Reattach to known Tasks and persist stop requests across delayed admission and restart. Tool execution with an uncertain outcome requires outcome reconciliation before a fresh dispatch.
- Create, edit, pause, trigger, and delete linked Routine schedules through kagent. Project terminal occurrences once by upstream execution ID. Guild owns delivery to a Routine feed or new Thread, access, and Activity. Preserve historical unlinked Routines as readable records.
- Keep each member or workload's identity explicit at the boundaries. A Substrate Actor credential identifies execution. Guild derives Member authority for its product, while gateway policy governs direct connector execution.

## Pilot evidence and open work

The default Guild Assistant and mapped Agents execute through kagent. The hosted installation verifies delayed admission, live cancellation, restart reattachment, and linked native Routine creation, updates, trigger, and terminal delivery. Changes `604f9d3e`, `b599a85f`, `8db6dae2`, `1ed41ccb`, and `76bb7a08` record the recovery, cancellation, and scheduler boundaries. Recovery behavior depends on kagent's supported Task and checkpoint lifecycle. Full product equivalence for former coordinator features and in-progress scheduled execution visibility remains open.

This decision governs hosted execution in the hosted installation and supersedes the persistent Guild coordinator execution and scheduling design in [ADR 0001](0001-coordinator-worker-harness.md) for that scope. See [execution](../domain/003-execution.md).
