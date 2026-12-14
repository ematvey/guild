---
status: superseded
---

# Resolve the same corporate Member across MCP clients

> **Status: Superseded by the v0.9 architecture** ([docs/v0.9/00-architecture-overview.md](../v0.9/00-architecture-overview.md)). This record is historical.

Corporate OAuth establishes a stable Member principal across clients. Browser-capable direct clients authorize against the corporate identity provider for Agent Gateway. Guild uses trusted token exchange to give its Actor a short-lived gateway token for the same Member. The delegated token preserves the workload identity separately so authorization and audit can identify both the responsible Member and the acting client.

## Identity boundaries

- Resolve each verified issuer and subject to an immutable corporate Member key within the correct organization. Confirm subject mapping across OAuth registrations, including providers that issue pairwise subjects. A mutable email address or caller-supplied header cannot serve as the authorization principal. Corporate directory and team data come from verified identity claims or a trusted lookup.
- The gateway validates issuer, signature, intended audience and lifetime. The OAuth client learns the protected resource and authorization server through MCP metadata and uses the provider's supported registration and PKCE flow. The gateway applies one Member and team policy to the resolved identity.
- Trusted Guild infrastructure performs the exchange using the authenticated Member and the Actor bound to the current Session. Limit the token to this gateway and the allowed delegation scope and lifetime. Record the Actor or client as a distinct identity. Tokens stay in transport and credential plumbing and stay out of model prompts, results, durable chat history, and logs. [OAuth token exchange and Actor claims](https://www.rfc-editor.org/rfc/rfc8693.html) · [Agent Gateway MCP authentication](https://agentgateway.dev/docs/kubernetes/latest/documentation/mcp/auth/setup/)
- An exchanged token targets the audience accepted by the MCP resource policy. The resource policy also checks the requesting OAuth client and the required Member grant. The organization and personal routes keep separate authorization policies.
- A service-owned workload authenticates as a workload and receives explicitly assigned grants. Its credentials confer no Member impersonation rights. Gateway-to-vendor credentials form a separate boundary. A delegated upstream identity comes from trusted Member-to-account policy.

The kagent harness forwards the A2A caller bearer to each RemoteMCPServer that enables passthrough. A single execution therefore cannot use separate caller audiences through passthrough alone. Organization and personal grants remain distinct at the gateway. A mixed tool execution addresses one shared gateway resource. The gateway enforces distinct organization and personal route grants and exchanges the caller token when a downstream broker requires its own audience. Only the downstream token reaches that broker. [Agent Gateway backend token exchange](https://agentgateway.dev/docs/kubernetes/latest/documentation/security/backend-authn/token-exchange/standard/) [kagent tool authentication](https://www.kagent.dev/docs/kagent/latest/skills-and-mcp/about-tools/)

The shared policy requires independent caller and Actor identity for delegated execution. Before dispatch, the gateway verifies Actor proof and checks its binding to the authenticated Member and active Session. The installed kagent rejects an egress grant that combines caller-token passthrough and gateway credentials on the same origin, including an Actor JWT configured on a different header. The mixed-tool verifier therefore covers Member identity only. [kagent egress credential injection](https://kagent.dev/docs/kagent/latest/about/substrate-runtime/networking-and-egress/)

An Actor-only MCP route resolves the Actor through the kagent identity service. The returned Agent and Session identify the execution. A Member binding must come from a verified admission identity. The controller’s open-mode Session creator is supplied by the caller through `X-User-Id`, so a creator value from that mode cannot establish the Member principal. Direct MCP clients authenticate independently at Agent Gateway. The organization read endpoints advertise the issuer and required scope. A registered public client signs in with authorization code and S256 PKCE, and the gateway checks the organization audience and the connector’s Member role. Native desktop clients use an exact registered loopback callback, with `localhost` and `127.0.0.1` on the fixed enrollment port.

The kagent user API belongs behind verified OIDC ingress. In `trusted-proxy` mode the controller uses the forwarded token’s subject without validating its signature, so only the gateway and the controller’s separate Actor runtime boundary may reach the API. Restrict the user ingress to authorized operations and bind new Sessions to the verified issuer and subject. Session ownership from open mode is not evidence of authenticated admission. [kagent controller authentication](https://kagent.dev/docs/kagent/latest/about/substrate-runtime/identity/)

## Deployed architecture and verification

All clients — Guild, direct MCP clients (Claude Code, Codex), and external kagent submitters — authenticate against the same Keycloak realm and resolve to the canonical principal `human|<issuer>|<sub>`.

- **kagent admission:** Clients present a verified OIDC ID token at the shared Agent Gateway (`:4007`). The gateway verifies issuer, signature, audience, and `typ == "ID"`, enforces exact path matching, and stamps the canonical `X-User-Id: human|<issuer>|<sub>` header before forwarding to kagent.
- **Actor MCP & Hindsight resolution:** Substrate Actors carry a dedicated kagent Actor JWT. The shared Agent Gateway forwards Actor calls through the standalone `actor-identity-resolver`, which verifies the Actor JWT with kagent, looks up the Session's committed principal, and resolves organization roles, Workspace account mapping, and Hindsight bank scope directly from installation policy — without calling Guild.
- **Direct MCP clients:** Native Claude Code and Codex complete Keycloak Authorization Code + S256 PKCE on the shared organization listener and invoke permitted read tools directly without requiring Guild login.
- **Guild OIDC binding:** Guild binds the verified issuer and subject during OIDC sign-in, stores an encrypted refresh credential and cached ID token, and refreshes admission tokens under the Member's refresh lock. [Guild OIDC callback](../../server/pkg/httpapi/server.go) · [Actor hosted-files authentication](../../server/pkg/runtime/actor_auth.go)
