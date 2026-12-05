---
status: accepted
---

# Project kagent execution into Guild Threads

Keep the runtime transcript and context management with the kagent Session. Keep Guild's Member-facing Thread and Activity projections for access-controlled history, attachments, and continuity across the migration. This makes native execution durable while preserving the product transcript and its existing clients.

## Decision

- Link Guild Thread, Turn command, and Run to kagent Session and Task IDs. Keep cloned history readable. On the first hosted Turn, seed a new Session with a bounded excerpt of earlier text. Subsequent Turns use that Session's transcript.
- Observe A2A Task updates and reconcile from authoritative Task snapshots, including after missed acknowledgements or interrupted streams. Assemble deltas by artifact ID and account for replacements as well as appends. Deduplicate live and stored tool activity and settle terminal Runs once. Push live changes and reconnect snapshots through the Member WebSocket.
- Display tool actions when the harness emits them. Project explicitly published reasoning summaries separately from answers. A reasoning token count is usage telemetry. Summary availability depends on the configured provider and harness, and raw internal reasoning stays outside the projection.
- Generate a title with one bounded LLM request through Guild's configured gateway alias, independent of the Agent model. Use the first nonblank message only when the title gateway is absent. A configured call that fails or returns an empty title leaves the Thread eligible for a later attempt. Keep manual titles authoritative and copy Guild's title to the linked kagent Session.

## Pilot evidence and open work

The deployed pilot verified that captured tool activity renders in a browser. A2A reconnect and snapshot tests cover single terminal settlement and restored generation. Changes `99636ada` and `31e5c233` carry artifact reconciliation and terminal recovery. Scripted summaries reached the Member event path and Langfuse. The live provider probe returned reasoning usage without public summary text, so live summary availability and full trace parity remain open.

Title tests and live probes covered gateway-generated titles, both Guild rename paths, clearing, and synchronization to kagent. Changes `90cbee89`, `56d64e78`, `ad2c5990`, and `c445d1df` carry those behaviors.

See [execution](../domain/003-execution.md), [live state](../domain/005-live-state.md), and [deployment configuration](../deploy-nuances.md).

A changed deployment mapping applies to Threads without a kagent binding. A Thread with an existing binding continues through its stored target after the normal Guild Agent access check, provided the Guild Agent still has a configured mapping.
