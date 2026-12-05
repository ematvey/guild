---
status: accepted
---

# Expose corporate Integrations directly through Agent Gateway

Guild Actors, Claude, Codex, and other MCP clients connect directly to one corporate MCP endpoint on Agent Gateway. The gateway owns the published Integration catalog, tool schemas and revisions, Member and team grants, discovery filtering, dispatch, and upstream credential delegation. This puts access and execution in one place for every client. Guild owns its Agent and Thread product behavior and projects tool activity into chat.

## Policy and dispatch

- An Integration deployed at the gateway publishes stable names and schemas. The identity provider supplies people and team membership. Gateway policy binds verified Member or team identities to connector and tool grants. Separately scoped workload grants serve service-owned tasks.
- Apply the same rules to discovery and dispatch. A cached tool list grants no authority. Recheck current grants when the caller invokes a tool, including after an approval wait. Tool schemas and routing come from the same connector revision.
- Send exact-call decisions to the [shared approval service](0007-shared-tool-approvals.md). The gateway retains responsibility for the decision to dispatch and the downstream result. Actor and Member authentication follow [ADR 0006](0006-corporate-mcp-identity.md).
- The gateway selects upstream credentials and limits their scope to the requested resource and operation. Client-supplied identity headers cannot select an upstream account. The gateway strips client credentials before sending requests to connectors.
- Personal MCP connections and paired Machine tools retain their own access boundaries. This decision governs the corporate tool catalog.

Agent Gateway supports MCP tool authorization and upstream token exchange. These capabilities inform the design. Integration and client compatibility require separate verification. [Gateway authorization](https://agentgateway.dev/docs/kubernetes/latest/documentation/security/authorization/) · [Gateway MCP token exchange](https://agentgateway.dev/docs/kubernetes/latest/documentation/security/backend-authn/token-exchange/mcp/)

## Deployed pilot and cutover

The experiment uses one gateway Service with separate Guild Actor and Kubernetes workload paths into one Workspace connector. The workload discovers one Gmail search tool and uses a gateway-assigned Workspace identity. The Actor path exposes a broader catalog and consults Guild for live reach and exact-call approval. Scripted kagent turns verified approved Gmail, Calendar and Drive reads, including path-scoped generic reads, and a Drive file round trip. Ordinary Guild Agents still use the Guild org MCP broker. [Deployed gateway configuration contract](../deploy-nuances.md#mcp-gateway) · [Guild connector and authorization routes](../../apps/server/src/platform/http/org-mcp-tools.ts)

The isolated Codex CLI 0.174.0 fixture completed native OAuth login from Agent Gateway protected resource metadata using a pre-registered client and S256 PKCE. Codex discovered the catalog, ran a synthetic read, and received an approval link from a write call. The Member approved the exact call through the OAuth page, and Codex retried with the reference in MCP request metadata. The connector dispatched once and rejected replay at the gateway. This exercised the actual client without a model call. The authorization server used loopback HTTP because the CLI fixture could not establish trust in its disposable certificate. Public HTTPS onboarding remains open. [OpenAI MCP authentication](https://developers.openai.com/plugins/build/auth)

Claude Code 2.1.332 completed the same isolated OAuth, discovery, read, and exact-call write checks. It signed in with a pre-registered PKCE client using Keycloak's `offline_access` grant. A loopback API stub supplied deterministic tool requests. Claude received the approval link, retried with the approval reference in a reserved tool argument, and received a denial on replay. The gateway removed the reference before dispatch and recorded one write. This verified the native MCP client without contacting a model provider. [Claude Code MCP documentation](https://code.claude.com/docs/en/mcp)

The private Kubernetes approval pilot serves a synthetic MCP connector through Agent Gateway. A direct OAuth probe discovered the issuer and tools, completed a read, approved an exact write over HTTPS, and observed one downstream write. The gateway refused changed arguments and replay. The processor removed the approval reference before forwarding. The route has no public ingress and uses a synthetic corporate Member.

The private pilot filters `tools/list` with the same PostgreSQL tool grants that its ExtMCP processor checks before dispatch. A grant revoke removed the write from discovery and blocked its invocation on an already initialized MCP connection. Restoring the grant made the tool available again without restarting the gateway. Linking grant administration to corporate teams remains open.

The downstream catalog, approval page, and claim transaction use a common effective policy for explicit Member grants and team memberships. An explicit Member denial wins over team grants. Conflicting connector revisions block the tool, and any applicable approval requirement is enforced. In the live pilot, removing membership hid the pending request and blocked a decision and an approved dispatch. The policy store supports team membership supplied by the installation. A corporate directory feed remains open.

The pilot establishes common connector execution. The cutover requires one corporate OAuth endpoint and matching catalog, grants, delegated identity, exact-call approval, and audit evidence for the same Member in Guild, Claude and Codex. Each client must complete a delegated read and an approval-gated test write against an isolated target before its broker binding is removed. Extending the catalog to the remaining connectors and verifying their upstream scope remain open.
