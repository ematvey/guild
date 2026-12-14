---
status: superseded
---

# Correlate execution telemetry through OpenTelemetry

> **Status: Superseded by the v0.9 architecture** ([docs/v0.9/00-architecture-overview.md](../v0.9/00-architecture-overview.md)). This record is historical.

Guild owns product Run context. kagent owns generation and native tool observations. Substrate and Agent Gateway own their transport, policy and upstream execution observations. Carry W3C trace context across those boundaries and use an OpenTelemetry Collector to export the complete trace to the installation's Langfuse project. Keep the Activity read model and authorization audit records distinct from trace delivery.

## Contract

- Guild exports its Run and identity context under `guild.genai`. Correlation includes the Org, Member when applicable, Agent, Thread, Run, kagent Task and Session, and approval outcomes. A resumed execution preserves the Run context.
- The harness exports model inputs, outputs, reported usage and supported reasoning summaries. Gateway and tool spans add tool identity, timing, outcome and permitted payloads. Preserve transport parents so Langfuse can display a connected tree. Attribute spans to the component that observed the operation.
- Apply payload and identity policies at each producer. An installation can omit Member email while preserving the stable identifier. An explicitly exposed reasoning summary can appear in the product and the trace. A provider-reported reasoning-token count remains usage information. Raw internal reasoning stays outside this contract.
- For a shared tool call, the gateway records the authenticated principal, client or acting workload, connector and revision, tool, outcome and correlation IDs. Link the authorization decision and consumed approval when applicable. An audit record must survive telemetry loss. The shared approval processor records the W3C trace identifier with refusals and consumed claims when the gateway supplies it. The identifier supports audit lookup and carries no authorization authority. [Shared approval decision](0007-shared-tool-approvals.md)

Direct MCP tracing records the gateway-verified caller and the tool outcome. Payload capture requires an explicit connector and tool policy. The synthetic corporate read allows capture of its arguments and result. The gateway excludes credentials and other routes from this payload policy.

## Deployment evidence and gaps

The isolated project received real generations from Guild Assistant and a mapped specialist. Identity, model I/O and usage were verified, with complete ancestry on later sample runs. Scripted approval, restart and tool-call runs exercised correlated spans, tool I/O, approval counts and a failure outcome. The deployed harness passed fixtures for public summaries and reasoning-token counts. A stored-trace audit verified generation input, output, usage and complete Run ancestry for both live Agent samples. The approval fixture linked two model generations and two payload-bearing tool spans to a Run with one approval. The connector fixture linked three payload-bearing tool spans to its Run. The standalone summary fixture stored the public text separately from the answer and omitted the private fixture markers; that trace is not a Guild Run and has incomplete transport ancestry. A live provider call exposed a token count without returning summary text, so live summary parity is open. A direct corporate client’s approval request, consumed receipt, and blocked replay each correlate with the corresponding durable approval audit entry. Only the consumed request has an upstream write span. The write spans omit arguments, result bodies and approval links. Verify the same coverage for each supported harness and connector before claiming parity.

[Deployment settings](../deploy-nuances.md) · [Turn and Task projection](../domain/003-execution.md)
