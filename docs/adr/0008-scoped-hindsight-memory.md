---
status: accepted
---

# Keep reusable memory in scoped Hindsight banks

Hindsight owns the extraction, indexing, retention, and recall of reusable memory for Guild-hosted Agents. Guild owns the identity and access checks that select a bank. kagent Session history supplies conversational continuity, while Hindsight memory carries reusable knowledge across authorized Sessions. This replaces the workspace-backed memory and automatic reflection choices in [ADR 0001](0001-coordinator-worker-harness.md) for the hosted runtime.

## Decision

- A private bank belongs to one Org, Agent, and Member. A published bank belongs to one Org and Agent. Guild derives both addresses from authenticated context and current Agent access. The runtime receives recalled text as quoted context with separate private and published sections.
- Guild retains bounded Member message and final answer excerpts from completed hosted Turns in the Member’s private bank. The Turn Command holds pending retention until Hindsight accepts it, and retries use the same document ID. Existing published banks remain available for shared recall.
- Recall uses the incoming message and a bounded token budget per bank. Guild treats an unavailable or malformed bank as empty for that Turn and can still use valid results from the other bank. Hindsight credentials stay in the server deployment.

## Deployed evidence and limits

The hosted installation exercises owner-only private recall, exclusion of another Member's bank, existing published memory, deletion, and continuation when one bank returns a malformed result. A synthetic Turn combined private recall, attachments, and recovery after a paused approval. The hosted installation uses an isolated Hindsight database and verified a scratch restore. See the [hosted execution contract](../domain/003-execution.md#memory-and-files), [deployment configuration](../deploy-nuances.md#agent-execution-and-memory), and [bank client](../../apps/server/src/harness/memory.ts).

The private and published scopes cover the Guild product. A cross-client memory contract and bulk import of historical workspace memory require separate decisions about scope, consent, and retention.
