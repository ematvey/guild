---
status: accepted
---

# Resolve the same corporate Member across MCP clients

Corporate OAuth establishes a stable Member principal across clients. Browser-capable direct clients authorize against the corporate identity provider for Agent Gateway. Guild uses trusted token exchange to give its Actor a short-lived gateway token for the same Member. The delegated token preserves the workload identity separately so authorization and audit can identify both the responsible Member and the acting client.

## Identity boundaries

- Resolve each verified issuer and subject to an immutable corporate Member key within the correct organization. Confirm subject mapping across OAuth registrations, including providers that issue pairwise subjects. A mutable email address or caller-supplied header cannot serve as the authorization principal. Corporate directory and team data come from verified identity claims or a trusted lookup.
- The gateway validates issuer, signature, intended audience and lifetime. The OAuth client learns the protected resource and authorization server through MCP metadata and uses the provider's supported registration and PKCE flow. The gateway applies one Member and team policy to the resolved identity.
- Trusted Guild infrastructure performs the exchange using the authenticated Member and the Actor bound to the current Session. Limit the token to this gateway and the allowed delegation scope and lifetime. Record the Actor or client as a distinct identity. Tokens stay in transport and credential plumbing and stay out of model prompts, results, durable chat history, and logs. [OAuth token exchange and Actor claims](https://www.rfc-editor.org/rfc/rfc8693.html) · [Agent Gateway MCP authentication](https://agentgateway.dev/docs/kubernetes/latest/documentation/mcp/auth/setup/)
- A service-owned workload authenticates as a workload and receives explicitly assigned grants. Its credentials confer no Member impersonation rights. Gateway-to-vendor credentials form a separate boundary. A delegated upstream identity comes from trusted Member-to-account policy.

## Deployed pilot and verification

Guild's pilot sends a dedicated Actor JWT to Guild authorization. Guild asks the kagent controller to verify it, resolves the active Agent and Session to the Guild Member, and checks current access. The independent Kubernetes workload uses a projected audience-bound JWT and a policy pinning both ServiceAccount subject and UID. Its upstream Workspace identity is assigned by deployment policy. Both routes share the connector, with separate identity and catalog boundaries. Wrong audience, wrong workload identity, cross-route use and supplied acting-as identity were rejected in the pilot. [Actor authentication and Member resolution](../../apps/server/src/platform/http/actor-mcp.ts) · [Pilot callback](../../apps/server/src/platform/http/org-mcp-tools.ts)

An isolated Keycloak 26.8.2 realm and Agent Gateway verified the same stable subject across separately registered clients using authorization code with S256 PKCE. Standard token exchange preserved the subject, restricted the token to the MCP audience, capped expiry at the source token's expiry, and issued no refresh token. The gateway served the same synthetic MCP tool to both clients and denied tokens for other audiences. Standard exchange identifies the requesting OAuth client in `azp`. The per-Actor identity required by this decision needs a separate verified binding. Keycloak's RFC 8693 delegation flow with `act` is a preview feature. [Keycloak token exchange](https://www.keycloak.org/securing-apps/token-exchange)

Guild binds the verified issuer and subject during OIDC sign-in and stores an optional provider refresh token for account revalidation. Corporate MCP still needs a source credential authorized for delegated exchange. [Guild OIDC callback](../../apps/server/src/platform/http/oidc.ts)

Guild's OIDC routes completed two full sign-ins against the disposable Keycloak realm. They bound the existing OIDC Member to the same issuer and subject seen by the direct MCP registration, kept the same Member ID on the second sign-in, and stored a refresh credential. The realm granted `offline_access` to the Guild client and test Member because the login requests offline access for revalidation. The deployed Google sign-in and production corporate issuer setup remain separate verification targets.

A loopback fixture also loaded the encrypted refresh credential written by Guild's real callback. The Guild OAuth client redeemed it at the same issuer and exchanged the resulting access token for the MCP audience. Agent Gateway authenticated that token and the direct client's token as the same subject, exposed the same tool, and completed both synthetic reads. The exchange preserved the Member and identified the Guild OAuth client. Binding an individual Actor and integrating refresh rotation remain open.

Guild's corporate Actor identity callback validates a dedicated kagent credential, resolves the live Session's active Member, and compares that Member with the verified issuer and subject supplied by the gateway. The callback returns the Actor Session and Agent identity for policy and audit. The gateway must validate the corporate token before invoking it. The callback does not issue credentials or authorize a tool dispatch. [Corporate Actor identity callback](../../apps/server/src/platform/http/org-mcp-tools.ts)

Corporate OAuth for Claude and Codex and actual on-behalf-of exchange for Guild Actors are accepted target behavior. Provider registration, immutable subject mapping, team freshness and revocation strategy, key rotation, exchange policy, and validation against each target client remain open. Verify that one Member receives the same upstream identity and effective tool grants in each client, and that a workload cannot acquire those permissions using its own token.
