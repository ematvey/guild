# Architecture decisions

This index covers the Guild hosted architecture and the accepted target for shared model and MCP infrastructure. ADR 0002 remains current. ADR 0001 and ADRs 0003 through 0011 are historical records. The current hosted architecture is in [docs/v0.9/00-architecture-overview.md](../v0.9/00-architecture-overview.md). ADRs 0003 through 0011 depend on retired kagent, Agent Gateway, or Hindsight designs and are superseded by the v0.9 Substrate runtime.

| ADR | Decision | Status |
| --- | --- | --- |
| [0001](0001-coordinator-worker-harness.md) | Guild-owned persistent coordinator and workers | Historical design. Superseded by [0003](0003-kagent-hosted-runtime.md) and [0008](0008-scoped-hindsight-memory.md), and by the v0.9 architecture. |
| [0002](0002-isolated-deployment-configuration.md) | Develop clone isolation, deployment-owned OIDC, and reduced Control Center | Current. |
| [0003](0003-kagent-hosted-runtime.md) | kagent Sessions, Tasks and schedules on Substrate Actors | Superseded by the v0.9 architecture. Historical record. |
| [0004](0004-thread-history-and-a2a-projection.md) | Guild Thread and Activity projection, A2A and WebSockets, and independent title generation | Superseded by the v0.9 architecture. Historical record. |
| [0005](0005-direct-corporate-mcp.md) | One shared Agent Gateway for models and MCP, with shared catalog, policies, and personal credential lifecycle outside Guild | Superseded by the v0.9 architecture. Historical record. |
| [0006](0006-corporate-mcp-identity.md) | Corporate OAuth and on-behalf-of Actor tokens resolve to the same Member | Superseded by the v0.9 architecture. Historical record. |
| [0007](0007-shared-tool-approvals.md) | Shared approval service, exact single-use receipts, and cross-client audit | Superseded by the v0.9 architecture. Historical record. |
| [0008](0008-scoped-hindsight-memory.md) | Background private retention and scoped Hindsight recall | Superseded by the v0.9 architecture. Historical record. |
| [0009](0009-actor-authenticated-thread-files.md) | Direct gateway file links and Guild-owned publication | Superseded by the v0.9 architecture. Historical record. |
| [0010](0010-distributed-execution-telemetry.md) | Producer-owned OTLP spans and one correlated Run trace | Superseded by the v0.9 architecture. Historical record. |
| [0011](0011-private-operations-and-cutover.md) | Tailnet administration, recoverable deployment configuration, and explicit cutover gates | Superseded by the v0.9 architecture. Historical record. |
| [0012](0012-multiplayer-channels-and-team-executors.md) | Multiplayer channels, team-scoped channel credentials, and non-personal team executors | Proposed. |

The [domain model](../domain/) describes current product contracts. The [deployment guide](../deploy-nuances.md) describes installation duties. The [platform evaluation](../agent-platform-evaluation.md) records the options and sizing estimates used before these decisions.
