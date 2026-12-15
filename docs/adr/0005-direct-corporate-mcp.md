---
status: superseded
---

# Give the shared Agent Gateway ownership of MCP integrations

> **Status: Superseded by the v0.9 architecture** ([docs/v0.9/00-architecture-overview.md](../v0.9/00-architecture-overview.md)). This record is historical.

kagent Actors, Claude, Codex, and other MCP clients connect directly to MCP endpoints on one shared Agent Gateway deployment. The same deployment serves model traffic and has one private administrative interface. Use distinct listeners or routes when callers need different trust boundaries. The gateway owns the published Integration catalog, tool schemas and revisions, Member and team grants, discovery filtering, dispatch, and upstream credential delegation. This puts access and execution in one place for every client. Guild owns its Agent and Thread product behavior and projects tool activity into chat.

## Policy and dispatch

- An Integration deployed at the gateway publishes stable names and schemas. The identity provider supplies people and team membership. Gateway policy binds verified Member or team identities to connector and tool grants. Separately scoped workload grants serve service-owned tasks.
- Apply the same rules to discovery and dispatch. A cached tool list grants no authority. Recheck current grants when the caller invokes a tool, including after an approval wait. Tool schemas and routing come from the same connector revision.
- Send exact-call decisions to the [shared approval service](0007-shared-tool-approvals.md). The gateway retains responsibility for the decision to dispatch and the downstream result. Actor and Member authentication follow [ADR 0006](0006-corporate-mcp-identity.md).
- The gateway selects upstream credentials and limits their scope to the requested resource and operation. Client-supplied identity headers cannot select an upstream account. The gateway strips client credentials before sending requests to connectors.
- Deployment configuration defines the shared Integration catalog, routes, secret references, and tool policy. Store secret values in installation-managed secret infrastructure. Agent Gateway selects the credential for each upstream target. Guild has no Integration catalog, credential store, connector installer, tool discovery service, or MCP dispatch broker in this architecture.
- Personal MCP connections use a shared OAuth or credential service that owns consent, account binding, encrypted grants, refresh, and revocation. Use token exchange when the provider supports it and provider-specific endpoints where separate consent is required. The gateway binds personal upstream access to the verified Member and delegated client identity. Guild can link to connection management and display status supplied by shared services. Agents discover and use permitted tools through one personal MCP endpoint on Agent Gateway. Discovery and dispatch are scoped to the verified Member. Each upstream connection keeps its own credentials and permissions, and tool names distinguish the upstream source. Members manage connections themselves. Aggregation across multiple user-added servers is pending verification.
- Guild exposes product capabilities such as Thread file publication as scoped services. Those services check their own product permissions. kagent configures the MCP endpoints available to each Agent. Guild renders kagent tool events and presents decisions from the shared approval service.

Agent Gateway supports MCP tool authorization and upstream token exchange. These capabilities inform the design. Integration and client compatibility require separate verification. [Gateway authorization](https://agentgateway.dev/docs/kubernetes/latest/documentation/security/authorization/) · [Gateway MCP token exchange](https://agentgateway.dev/docs/kubernetes/latest/documentation/security/backend-authn/token-exchange/mcp/)

## Hosted gateway deployment and cutover

The hosted installation uses one shared Agent Gateway Service with separate Actor, direct OAuth client, and Kubernetes workload listeners/routes into shared organization and Workspace connectors. Actor requests resolve their active Session and canonical `human|<issuer>|<sub>` principal via the standalone `actor-identity-resolver` service backed by kagent, with no Guild dependency in the MCP or admission path. [Deployed gateway configuration contract](../deploy-nuances.md#guild-gateway-and-internal-routes)

The isolated Codex CLI 0.174.0 fixture completed native OAuth login from Agent Gateway protected resource metadata using a pre-registered client and S256 PKCE. Codex discovered the catalog, ran a synthetic read, and received an approval link from a write call. The Member approved the exact call through the OAuth page, and Codex retried with the reference in MCP request metadata. The connector dispatched once and rejected replay at the gateway. This exercised the actual client without a model call. The authorization server used loopback HTTP because the CLI fixture could not establish trust in its disposable certificate. Public HTTPS onboarding remains open. [OpenAI MCP authentication](https://developers.openai.com/plugins/build/auth)

Claude Code 2.1.332 completed the same isolated OAuth, discovery, read, and exact-call write checks. It signed in with a pre-registered PKCE client using Keycloak's `offline_access` grant. A loopback API stub supplied deterministic tool requests. Claude received the approval link, retried with the approval reference in a reserved tool argument, and received a denial on replay. The gateway removed the reference before dispatch and recorded one write. This verified the native MCP client without contacting a model provider. [Claude Code MCP documentation](https://code.claude.com/docs/en/mcp)

The private Kubernetes approval pilot serves a synthetic MCP connector through Agent Gateway. A direct OAuth probe discovered the issuer and tools, completed a read, approved an exact write over HTTPS, and observed one downstream write. The gateway refused changed arguments and replay. The processor removed the approval reference before forwarding. The route has no public ingress and uses a synthetic corporate Member.

The private pilot filters `tools/list` with the same PostgreSQL tool grants that its ExtMCP processor checks before dispatch. A grant revoke removed the write from discovery and blocked its invocation on an already initialized MCP connection. Restoring the grant made the tool available again without restarting the gateway. Linking grant administration to corporate teams remains open.

The downstream catalog, approval page, and claim transaction use a common effective policy for explicit Member grants and team memberships. An explicit Member denial wins over team grants. Conflicting connector revisions block the tool, and any applicable approval requirement is enforced. In the live pilot, removing membership hid the pending request and blocked a decision and an approved dispatch. The policy store supports team membership supplied by the installation. A corporate directory feed remains open.

The pilot establishes common connector execution. The cutover requires one corporate OAuth endpoint and matching catalog, grants, delegated identity, exact-call approval, and audit evidence for the same Member in Guild, Claude and Codex. Each client must complete a delegated read and an approval-gated test write against an isolated target before its broker binding is removed. Extending the catalog to the remaining connectors and verifying their upstream scope remain open.

The Kubernetes-managed shared gateway serves model traffic and exposes a
separate MCP listener. A direct, authenticated Firecrawl route on that listener
publishes the three read-only tools through a kagent RemoteMCPServer. The
gateway refuses calls without the route credential and enforces tool and
argument policy before dispatch. The verification identity can discover the
catalog independently of Guild. Member and team bindings, the other shared
connectors, and personal consent and delegation remain cutover requirements.

## Direct organization connector verification

The shared gateway exposes direct read-only Grafana and Slack routes. Gateway
policy restricts discovery and invocation to each connector's enabled read
tools. Grafana's upstream authorization headers come from a Kubernetes
Secret referenced by the backend. Slack's upstream account belongs to its
connector deployment. Restricted service clients completed live reads without
Guild, and kagent discovered both catalogs through the shared gateway.
The organization routes also accept a scoped token from the hosted installation's
Keycloak realm. A direct verifier exercised discovery for Firecrawl, Grafana
and Slack and completed Grafana and Slack reads. All three routes rejected
tokens with the wrong audience. A kagent ADK Turn completed a
Grafana read by forwarding the Keycloak bearer from the incoming A2A request.
Turns with a missing bearer or a token for another audience omitted the
protected tool. The verifier used a scripted model. Member grants and
production Agent bindings remain cutover requirements.

## Personal OAuth broker

The isolated personal OAuth pilot evaluates ContextForge for upstream consent
and per-Member grant storage. Its authenticated API exposes authorization,
callback and token status endpoints. A disposable provider exercised PKCE
consent, refresh of a short-lived grant, denial for a second authenticated
identity, and removal of the fixture connection. The broker returned only the
short-lived access token to the authorized caller. The pilot's private MCP
route through Agent Gateway also completed an upstream tool call using the
owner's stored grant with token retrieval disabled. The broker denied
initialization of the private virtual server for a second authenticated
Member. Agent Gateway remains the client-facing entry point. A shared identity provider must bind the same verified subject
to consent and tool execution before a personal connector is enabled. The
pilot must prove consent, refresh, account isolation, and revocation with the
installation's provider. Existing Guild records remain available until that
verification passes. [ContextForge upstream OAuth](https://ibm.github.io/mcp-context-forge/1.1.x/manage/oauth/)

The personal route and broker verify a dedicated Keycloak audience. A
scripted kagent ADK Turn forwarded that Member token from its A2A request,
discovered the Member's private tool and read the disposable upstream through
the stored grant. The same Agent omitted the tool when the caller sent no
token or a token for the organization MCP audience. The broker keeps upstream
token retrieval disabled.

## Acceptance criteria

- The isolated installation has one Agent Gateway deployment. Its private admin interface serves the configuration for the model and MCP routes used by kagent and direct clients.
- With Guild stopped, a separately authenticated client can discover and invoke its permitted shared tools. A write requiring approval uses the same shared service as a request surfaced in Guild.
- A personal tool works for its connected Member through the shared infrastructure. Requests missing delegation or carrying another Member's identity fail. Provider consent, refresh and revocation work without Guild storing or forwarding upstream credentials.
- Once each binding is verified, remove the Guild catalog, secret, and broker paths associated with that binding. Preserve existing account grants where the provider permits migration and direct affected Members to reauthorize when it requires fresh consent.

The organization read routes for Grafana, Slack and Firecrawl use explicit Member grants in Keycloak and tool allowlists in Agent Gateway. Import the Member grants only after verifying that each connector is enabled and that its organization audience grants read access. Agent selection and its tool ceiling still constrain native calls from an Agent. The read roles do not grant write or personal access.

Native kagent tool bindings must preserve the grant profile of the Guild Agent they replace. A shared kagent Agent can carry a static catalog only when all mapped Guild Agents have compatible grants. Where profiles differ, admit new Sessions to a kagent Agent selected for the applicable grants and retain the binding of existing pinned Sessions until their cutover is verified.

## Hosted deployment

The isolated Guild server does not publish or broker an organization or personal integration catalog. Agent Gateway serves the external MCP endpoints. kagent AgentTemplates bind their tools. Existing personal connections are outside the migration, and Members reconnect in the shared personal broker. Guild retains Thread, machine, hosted file and approval UI responsibilities.
