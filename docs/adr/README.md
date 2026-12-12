# Architecture decisions

This index covers the Guild hosted architecture and the accepted target for shared model and MCP infrastructure. **Accepted** records a design decision. The evidence
column summarizes what the isolated deployment exercised. Corporate OAuth,
cross-client approvals and normal Agent cutover remain implementation gates.
The Develop snapshot is tracked as draft PR #116.

| ADR | Decision | Deployment evidence and remaining work |
| --- | --- | --- |
| [0001](0001-coordinator-worker-harness.md) | Guild-owned persistent coordinator and workers | Historical design. [0003](0003-kagent-hosted-runtime.md) supersedes hosted execution and scheduling, and [0008](0008-scoped-hindsight-memory.md) supersedes hosted memory in the hosted installation. |
| [0002](0002-isolated-deployment-configuration.md) | Develop clone isolation, deployment-owned OIDC, and reduced Control Center | Separate cluster and storage, real sign-in, public Work and Control Center bundles. |
| [0003](0003-kagent-hosted-runtime.md) | kagent Sessions, Tasks and schedules on Substrate Actors | Mapped Agent execution, delayed admission, reconnect, stop and linked Routines exercised. Former coordinator parity and live schedule projection remain open. |
| [0004](0004-thread-history-and-a2a-projection.md) | Guild Thread and Activity projection, A2A and WebSockets, and independent title generation | Cloned history, tool actions, title synchronization and scripted summaries exercised. Live provider summaries remain open. |
| [0005](0005-direct-corporate-mcp.md) | One shared Agent Gateway for models and MCP, with shared catalog, policies, and personal credential lifecycle outside Guild | One shared Workspace connector serves separate Actor and workload routes. Corporate catalog and client parity, the wider connector set, and broker cutover remain open. |
| [0006](0006-corporate-mcp-identity.md) | Corporate OAuth and on-behalf-of Actor tokens resolve to the same Member | Actor JWT and projected workload credentials exercised. Corporate subject mapping, token exchange and direct client sign-in remain open. |
| [0007](0007-shared-tool-approvals.md) | Shared approval service, exact single-use receipts, and cross-client audit | Guild Task static rules and model judge are deployed. The Guild Approvals SSO inbox and single-use processor claims are verified separately. Connecting both to the same live shared Gateway route remains open. |
| [0008](0008-scoped-hindsight-memory.md) | Background private retention and scoped Hindsight recall | Isolation, recall, background private retention, deletion and scratch restore exercised. Bulk import and cross-client retention remain open. |
| [0009](0009-actor-authenticated-thread-files.md) | Direct gateway file links and Guild-owned publication | Actor-authenticated download and retry-safe upload through stock Substrate. Native Gmail files, upper payload limits and corporate file delivery remain open. |
| [0010](0010-distributed-execution-telemetry.md) | Producer-owned OTLP spans and one correlated Run trace | Assistant and specialist traces, scripted approval and tool lineage, and fixture reasoning usage exercised. Public summary and cross-client trace parity remain open. |
| [0011](0011-private-operations-and-cutover.md) | Tailnet administration, recoverable deployment configuration, and explicit cutover gates | Dashboard API, store restores, signer reconstruction and topology recovery inputs verified. Another-host restore and corporate cutover remain open. |

## Cross-client cutover checklist

- The same corporate Member in Guild, Claude, and Codex sees matching tool
  names, schemas, and authorized scopes. Verify team membership, revoked
  access, and upstream account mapping.
- Each client completes a delegated read and an approval-gated reversible
  write through the same Agent Gateway service on an isolated target.
  Guild chat and the corporate approval page use the same approval record.
- A changed argument, changed connector revision, expired approval,
  revoked grant, wrong principal and replay all fail. Concurrent retries
  produce at most one upstream dispatch. Audit evidence identifies the
  Member, acting client, approval, connector and outcome.
- Verify files, tool activity, trace correlation and recovery through the
  same client flows before retiring the corresponding Guild broker binding.

The [domain model](../domain/) describes product contracts. The
[deployment guide](../deploy-nuances.md) describes installation duties. The
[platform evaluation](../agent-platform-evaluation.md) records the options and
sizing estimates used before these decisions.
