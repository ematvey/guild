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

## Hosted installation

Guild applies static shell rules and the approval judge at the kagent
approval pause. Static forbids take precedence. An undecided call in
Approve for me is sent to the configured model gateway, with a human
decision requested when the model declines or provides no usable verdict.
The Thread journal holds these decisions. Guild records the actual tool
result after resume and omits the ADK confirmation placeholder.

The separate Guild Approvals app uses the hosted installation's Keycloak realm. Its
inbox, exact-call decisions, argument matching and single-use processor
claims have been verified using synthetic requests. The shared Gateway
routes and normal Guild/kagent tool traffic use their existing approval
paths. A shared live route backed by the new app remains a cutover gate.

## Pilot verification

The hosted installation uses the Guild Thread approval journal and a database uniqueness gate. Its authorization callback checks the active Actor's live reach, exact kagent Task, namespaced tool and canonical arguments, and consumes the Guild approval once before the gateway executes. Tests covered argument and tool mismatch and concurrent claiming. A live scripted Workspace read used one receipt per call after Guild recorded approval. This Guild-specific callback claims receipts from the Thread journal. [Guild approval claim](../../apps/server/src/platform/store/thread.ts) · [Gateway authorization callback](../../apps/server/src/platform/http/org-mcp-tools.ts) · [Pilot execution contract](../domain/003-execution.md#tools-and-approval)

In an isolated OAuth fixture, Agent Gateway's HTTP external authorization returned an approval link to both gateway-authenticated test clients and stopped the call before connector dispatch. The TypeScript MCP SDK 1.32.2 exposed the link in a transport error with a 2025-11-25 MCP upstream. The single-target OpenAPI fixture instead advertised 2026-07-28 during initialization, which this SDK rejected. Treat the HTTP denial as evidence of enforcement and link delivery only. A protocol-level approval response and successful retry still need verification in the target clients. [MCP elicitation and protocol compatibility](https://ts.sdk.modelcontextprotocol.io/v2/servers/elicitation)

A separate loopback fixture tested exact-call retry against a disposable SQLite approval store and a synthetic write tool. The direct OAuth client requested approval and both clients retried under the same Member identity. One of six concurrent attempts consumed the receipt, and the connector recorded one write. Pending, changed-argument, changed-revision, revoked-grant, expired, and replayed requests were denied. The fixture applied the human decision directly to the test record.

Agent Gateway's ExtMCP request guardrail can enforce approvals at the MCP method layer. In the fixture it returned the approval URL in a regular `tools/call` result with `isError: true`, which the TypeScript MCP SDK parsed. The processor received the verified Member and OAuth client via gateway metadata, and the bearer token stayed at the gateway. The same exact-call and concurrent-retry checks passed through this path. The connector recorded no additional dispatch when the processor became unavailable. The shared service must check current grants before creating or consuming an approval because request guardrails can reject a call before the gateway's MCP authorization runs. [Agent Gateway remote guardrails](https://agentgateway.dev/docs/standalone/latest/documentation/mcp/guardrails/setup/) · [Guardrail processor ordering](https://agentgateway.dev/docs/kubernetes/latest/documentation/mcp/guardrails/processors/)

A disposable PostgreSQL fixture checked the current grant and connector revision and consumed the receipt in the same transaction that wrote the claim audit record. An approved receipt survived an ExtMCP processor restart. Six concurrent retries from two OAuth clients produced one connector write and one claim record with the verified Member and calling client. This audit row records the claim.

The isolated approval page fixture accepted the link from the MCP result and signed in through a separate OAuth client with S256 PKCE. It showed the exact pending call to the verified Member and wrote the decision and approver identity to PostgreSQL. A second Member could not open the request. Anonymous posts, wrong browser origin, invalid CSRF token, and a second decision were rejected. The decision survived processor restart, and retries through Agent Gateway dispatched once. The fixture verified the OAuth redirects and HTML form over HTTPS using an HTTP session.

The installation checkout contains a separately packaged ExtMCP approval processor, PostgreSQL schema, and private deployment manifests. The processor authenticates calls from Agent Gateway, verifies the configured issuer and checks the live grant and Actor context before dispatch. A native Claude fixture passed through the independent process, with one persisted claim and one connector write. The image passed a separate non-root runtime test.

The same installation image packages a separate OAuth decision-page process. PostgreSQL holds single-use login state, short-lived browser sessions and the decision. The independent page and processor passed the Claude write flow together. Restarting the page during OAuth preserved the pending login, and restarting the processor preserved the approved receipt. The page deployment manifest passed an API-server dry run.

The private Kubernetes pilot runs the processor, HTTPS page, synthetic Keycloak issuer and a dedicated PostgreSQL volume in its own namespace. A labelled probe verified OAuth, exact-call approval and one persisted claim. The claim survived a PostgreSQL restart and an unlabelled Pod could not connect to either approval service. The probe was removed after verification. The pilot has no public ingress and uses synthetic data.

Agent Gateway now carries an internal dispatch ID from the receipt claim into the ExtMCP response phase in the private pilot. The processor records a successful tool result or a tool-reported error against the same claim and Member and caller context. Live verification covered both paths. Unobserved results remain unconfirmed and the receipt stays consumed. The processor records verified call refusals for missing grants, approval-required calls and failed receipt claims. Live verification distinguished mismatched receipts, replay and expiry. A synthetic connector also committed a write and disconnected before responding. The audit retained a consumed receipt with no observed result, the Gateway denied replay, and the connector counted one write. Six independently initialized MCP clients also raced one approved receipt. The Gateway admitted one dispatch, the connector counted one write, and the audit recorded five replay refusals.

The live private pilot also exercised a cross-client retry. A Guild Thread requested the exact write through a kagent Actor. The Member approved it in the OAuth page, and the same Member's independent OAuth client consumed the receipt through the shared Gateway. The connector count increased by one, the approval retained the requesting Actor Session, the claim recorded the direct dispatch client, and replay from the requesting Actor was denied.

The private Guild pilot handles configured corporate tool decisions through the shared service. The Guild approval route prepares and decides the exact call using the verified Member and linked Actor Session, then resumes the native kagent Task. Agent Gateway claims the receipt by the original call ID and canonical arguments. A live scripted write used only the Guild approval route and produced one audited successful receipt claim.

Native Codex and Claude Code connected directly to the live private Gateway with OAuth bearers issued by the pilot realm. Each discovered the connector, performed a read, requested a write, and retried after approval through the corporate decision page. Each test counted one write and verified replay denial. Those write tests acquired the OAuth bearers outside the clients. Both native clients also completed S256 PKCE through live Gateway discovery with their own client registrations. Claude confirmed an authenticated MCP connection and Codex discovered tools and performed a read. Claude requests the offline access scope.

Before retiring the Guild broker, verify the [corporate MCP cutover](0005-direct-corporate-mcp.md#deployed-pilot-and-cutover) with the shared approval page and Guild chat against the same records. Include revoked grants, changed arguments and connector revision, expiry, concurrent replay and cross-client audit attribution. Use a reversible test write on an isolated connector target and count upstream dispatches.

## Gateway transport

The Kubernetes-managed gateway authenticates to the approval processor with a
client certificate from a dedicated trust root. The processor verifies the
certificate and separately checks the verified Member, caller, connector
revision and exact call. Kubernetes Secrets hold the private keys. A private
network policy restricts the processor listener to the shared gateway.

A direct corporate OAuth client verified tool discovery, live grant revocation,
an HTTPS approval, a single approved synthetic write, and replay rejection
through the shared gateway. The concurrent receipt probe dispatched once across
six initialized MCP sessions. The Guild Actor route has its own delegation
cutover requirement.
