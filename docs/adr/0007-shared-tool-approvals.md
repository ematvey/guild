---
status: accepted
---

# Share exact-call approval and audit across MCP clients

A shared approval service owns tool approval requests, human decisions, expiry, and single-use dispatch receipts. Agent Gateway consults the service before dispatch. Guild chat and the corporate OAuth approval page display and submit decisions against the same record. Claude, Codex, and other clients can present the approval link when they have no native approval UI. The link takes the approver to an authenticated decision page and carries no approval authority itself.

## Dispatch contract

1. Resolve the authenticated principal, connector and revision, canonical tool name, and exact arguments. Record the requesting client or Actor and its Run or MCP correlation separately. Bind the approval to that principal, connector revision, tool, canonical arguments and expiry. Canonicalize only representation details such as object key order. Preserve values and array order, and bind the effective arguments that will reach the connector.
2. Apply current Member and team grants before asking for approval. Show the action and its arguments to a permitted approver through either surface. Record the decision and approver identity once. A denial, timeout, changed connector revision, changed argument, or principal mismatch blocks dispatch.
3. Recheck current grants and the approval requirement at dispatch. Atomically claim one valid receipt for the exact call before contacting the upstream. One concurrent claimant can proceed. An uncertain upstream outcome leaves the receipt consumed. Replaying the request requires a fresh decision after checking the prior outcome.
4. Emit a correlated audit record for the authenticated principal, the calling client or Actor, connector and revision, tool, policy decision, approval and receipt, dispatch, and result. Record the upstream identity where policy permits and retain correlation for denied, expired, replayed and uncertain outcomes. Keep credentials out of the record and apply the deployment payload policy to arguments and results.

A paused call must produce a client-visible approval reference from which the same invocation can be retried with its receipt. The exact MCP error or result format and how client-specific resume flows carry receipts remain implementation choices. kagent HITL can present and resume the shared decision while the gateway remains its enforcement point.

## Deployed pilot and verification

The experiment uses the Guild Thread approval journal and a database uniqueness gate. Its authorization callback checks the active Actor's live reach, exact kagent Task, namespaced tool and canonical arguments, and consumes the Guild approval once before the gateway executes. Tests covered argument and tool mismatch and concurrent claiming. A live scripted Workspace read used one receipt per call after Guild recorded approval. The current callback is Guild-specific and the pilot has no shared approval page or cross-client durable receipt contract. [Guild approval claim](../../apps/server/src/platform/store/thread.ts) · [Gateway authorization callback](../../apps/server/src/platform/http/org-mcp-tools.ts) · [Pilot execution contract](../domain/003-execution.md#tools-and-approval)

In an isolated OAuth fixture, Agent Gateway's HTTP external authorization returned an approval link to both gateway-authenticated test clients and stopped the call before connector dispatch. The TypeScript MCP SDK 1.32.2 exposed the link in a transport error with a 2025-11-25 MCP upstream. The single-target OpenAPI fixture instead advertised 2026-07-28 during initialization, which this SDK rejected. Treat the HTTP denial as evidence of enforcement and link delivery only. A protocol-level approval response and successful retry still need verification in the target clients. [MCP elicitation and protocol compatibility](https://ts.sdk.modelcontextprotocol.io/v2/servers/elicitation)

A separate loopback fixture tested exact-call retry against a disposable SQLite approval store and a synthetic write tool. The direct OAuth client requested approval and both clients retried under the same Member identity. One of six concurrent attempts consumed the receipt, and the connector recorded one write. Pending, changed-argument, changed-revision, revoked-grant, expired, and replayed requests were denied. The fixture applied the human decision directly to the test record. The corporate approval page, Guild chat projection, and deployment-grade persistence and audit remain open.

Before retiring the Guild broker, verify the [corporate MCP cutover](0005-direct-corporate-mcp.md#deployed-pilot-and-cutover) with the shared approval page and Guild chat against the same records. Include revoked grants, changed arguments and connector revision, expiry, concurrent replay and cross-client audit attribution. Use a reversible test write on an isolated connector target and count upstream dispatches.
