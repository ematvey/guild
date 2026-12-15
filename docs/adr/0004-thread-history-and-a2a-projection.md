---
status: superseded
---

# Project kagent execution into Guild Threads

> **Status: Superseded by the v0.9 architecture** ([docs/v0.9/00-architecture-overview.md](../v0.9/00-architecture-overview.md)). This record is historical.

Keep the runtime transcript and context management with the kagent Session. Keep Guild's Member-facing Thread and Activity projections for access-controlled history, attachments, and continuity across the migration. This makes native execution durable while preserving the product transcript and its existing clients.

## Decision

- Link Guild Thread, Turn command, and Run to kagent Session and Task IDs. Keep cloned history readable. The Guild Thread retains its transcript across Sessions.
- When a Thread with existing history needs a new kagent Session for any reason, including an absent or cleaned-up Session, persist a Guild Thread event once for the replacement Session. Display “Session was restored from transcript” inline using the same presentation as a compaction event. Include the event in the durable history and normal Member WebSocket projection. A new Thread with no earlier history has no restoration event.
- Provide the Agent with access-controlled Guild tools to read and search the full history of the current Thread. Reuse the `thread_history` and `thread_search` behavior now in `server/pkg/mcptools/handler.go` (pre-experiment source at `2cd1be6f`). History retrieval happens through these tools and replaces bounded prior-message injection when opening a Session.
- Observe A2A Task updates and reconcile from authoritative Task snapshots, including after missed acknowledgements or interrupted streams. Assemble deltas by artifact ID and account for replacements as well as appends. Deduplicate live and stored tool activity and settle terminal Runs once. Push live changes and reconnect snapshots through the Member WebSocket.
- Display tool actions when the harness emits them. Persist pre-tool commentary and thinking as separate durable step `assistant_message` events ordered before each tool round so only the post-tool text becomes the final visible answer outside the collapsed work summary. Project streamed thinking parts separately from visible answers when the Harness declares `guild.dev/thinking: "true"` and emits `https://guild.dev/extensions/thinking/v1` part metadata; non-emitting Harnesses suppress thinking projection. A reasoning token count remains usage telemetry.
- Generate a title with one bounded LLM request through Guild's configured gateway alias, independent of the Agent model. Use the first nonblank message only when the title gateway is absent. A configured call that fails or returns an empty title leaves the Thread eligible for a later attempt. Keep manual titles authoritative and copy Guild's title to the linked kagent Session.

## Manual compaction

- A kagent `Harness` advertises its verified headless compaction syntax through `metadata.annotations["guild.dev/compaction-command"]`. For example, a harness verified to interpret `/compact` can advertise that literal value. No CRD schema change is required.
- Guild resolves the Harness for the Thread's active Session and checks that the annotation describes a command it recognizes for that harness. The Work UI offers manual compaction and enables its slash-command entry point only when Guild advertises this capability for the Thread. An absent, unknown, or invalid annotation, or an unresolved Harness, leaves manual compaction unavailable.
- The server revalidates the capability before executing. Guild sends the configured command unchanged to the same Session, without normal prompt enrichment. Confirm compaction using the harness outcome before recording the durable Thread compaction event and projecting it over the Member WebSocket.
- This decision is pending implementation and end-to-end verification against the first supported harness.

## Context occupancy

- A harness can advertise an optional A2A extension for Session context occupancy. The report carries the Session ID, occupied tokens, and context-window limit. Guild accepts a valid report for the Thread's active Session and publishes it through the existing Member WebSocket `context_usage` frame.
- Work displays the context meter only when Guild has a valid reading for the active Session. Clear the reading after compaction or Session replacement until a new report arrives. Task-lifetime usage counts remain available for usage accounting.
- Implementation is pending. Verify that the deployed kagent path preserves the harness's extension and report metadata.

## Pilot evidence and open work

The deployed pilot verified that captured tool activity renders in a browser. A2A reconnect and snapshot tests cover single terminal settlement and restored generation. Changes `99636ada` and `31e5c233` carry artifact reconciliation and terminal recovery. Scripted summaries reached the Member event path and Langfuse. The live provider probe returned reasoning usage without public summary text, so live summary availability and full trace parity remain open.

Title tests and live probes covered gateway-generated titles, both Guild rename paths, clearing, and synchronization to kagent. Changes `90cbee89`, `56d64e78`, `ad2c5990`, and `c445d1df` carry those behaviors.

See [execution](../domain/003-execution.md), [live state](../domain/005-live-state.md), and [deployment configuration](../deploy-nuances.md).

A changed deployment mapping applies to Threads without a kagent binding. A Thread with an existing binding continues through its stored target after the normal Guild Agent access check, provided the Guild Agent still has a configured mapping.

The restoration event and Guild history tools are accepted decisions pending implementation. The disposition of legacy queued and in-flight commands remains open.
