---
status: superseded
---

# Keep operator access private and gate the cutover

> **Status: Superseded by the v0.9 architecture** ([docs/v0.9/00-architecture-overview.md](../v0.9/00-architecture-overview.md)). This record is historical.

The isolated deployment uses a Develop data and configuration clone, separate backing services, and a public Guild origin protected by the configured identity provider. Keep kagent administration on a tailnet-only endpoint. Allow the dashboard workload to reach its controller on the controller API port. The controller, object store, signer and private MCP listeners use internal access rules.

Keep fixture Agents, mock tools, credentials, and deployment addresses in installation-owned configuration. The product repository holds generic deployment artifacts. Save the gateway topology, workload bindings, upstream image references and patches, and restoration procedures as part of the operating configuration. Protect snapshots and secrets at rest. When a ServiceAccount is recreated, re-render gateway policy with its current UID and issuer keys before allowing it to call tools.

## Release and rollback gates

- Keep the draft PR into Develop reviewable. Pin runtime and connector inputs, validate the Helm render and migrations, run local regression checks, and verify the ready image and public frontend bundles. Installing a new configuration and merging code are separate decisions.
- Restore Guild, kagent and Hindsight data into isolated targets and compare durable identifiers, counts and fingerprints. Check object references, approved connector bundles, scopes, and the service-specific recovery procedure. Verify signing material through a constrained challenge. Leave the active deployment available during the rehearsal.
- Prove cross-client catalog and principal parity, a delegated read, and an approved test write on the same shared MCP service before switching the normal Guild Agent bindings. Verify denied requests, stale grants and revisions, changed arguments, receipt replay, attribution and client-facing approval behavior. Keep the current broker available until those gates pass.
- Treat a tool dispatch with an uncertain outcome as a reconciliation case. The rollback must preserve receipts, prevent repeat dispatch, and leave linked Tasks observable. An image or config rollback must also preserve each data store and credential boundary.

## Deployment evidence and gaps

The isolated release passed public HTTPS and OIDC login, a browser check for the reduced administration surface, and a private kagent dashboard test covering the actual Agents, Models, MCP servers, Namespaces and Sessions APIs. The dashboard needed a network-policy rule for the UI pods to reach the controller. Verified scratch restores covered all three PostgreSQL stores and existing integration configuration, encrypted credentials, grants and bundle fingerprints. The encrypted connector topology snapshot covers the shared listener and its identity resources. A scratch signer reconstructed on the installation host signed the same challenge and denied unauthorized identities and scopes. A different-host restore, a cross-client test write and normal broker cutover remain open.

[Deployment procedure](../deploy-nuances.md) · [Helm chart procedure](../../deploy/kubernetes/README.md)

## Shared gateway deployment

Operate one Agent Gateway deployment in the hosted installation with a private admin
interface. Bind the model and MCP callers to the appropriate listeners or
routes. Preserve route-level identity checks and network isolation when
consolidating. Verify model routing, shared and personal tool access, and
approval behavior before removing redundant gateway workloads. Use the
[shared gateway acceptance criteria](0005-direct-corporate-mcp.md#acceptance-criteria)
to verify that Guild can operate as a kagent client.

Use the Agent Gateway Kubernetes control plane and Gateway API resources for the
shared installation. Configure the OpenAI-compatible listener and model
resources on the gateway. Each kagent OpenAI `ModelConfig` names a gateway model
and uses the gateway Service URL with its `/v1` suffix. Its AgentTemplate
references that ModelConfig. When model ingress requires a key, the ModelConfig
references the gateway caller key. Upstream provider credentials remain with
the gateway. kagent AgentTemplates bind authorized MCP tools through
`RemoteMCPServer` resources pointing at the shared gateway MCP listener.

Verify programmed Gateway resources, a model response from a mapped kagent
Agent, authorized MCP discovery and invocation, and a gateway policy denial.
Use the provider configured for the installation and preserve the existing
deployment trust boundaries.
[Agent Gateway's kagent integration guide](https://agentgateway.dev/docs/kubernetes/latest/integrations/agent-runtimes/kagent/) ·
[kagent's Agent Gateway model setup](https://www.kagent.dev/docs/kagent/latest/setup/model-providers/byo-agentgateway/)

The hosted installation serves models, direct corporate MCP, connector traffic and
Actor-facing proxies from one active Agent Gateway data plane. The private
dashboard reports the Kubernetes-managed gateway. Existing service names route
to that data plane. Corporate Actor delegation, native approval and Workspace
workload access were exercised there. The general personal MCP fixture still
requires end-to-end verification. Gateway consolidation and Integration
ownership are separate acceptance gates. Guild's catalog and personal grant
storage remain in use until the corresponding shared policy and consent paths
are verified.

Before replacing a kagent admission principal, reconcile live Guild Thread Session references against kagent’s persisted creator and the verified identity mapping. Preserve access to referenced Sessions and retain unrelated kagent Sessions with their own owners. The cutover does not rewrite identities based on identifier shape alone.

All kagent sessions use the canonical verified principal `human|<issuer>|<sub>` stamped by Agent Gateway from the verified OIDC ID token. No custom owner-claim mapping is required; cutover aligns Guild's `users.oidc_issuer`/`oidc_subject` with the installation's Keycloak realm.

A federated sign-in bootstrap requires the upstream identity provider to accept the exact broker callback. Verify that the broker receives the callback and links the upstream identity to the verified existing Member before changing the Guild issuer. Keep the issuer cutover independent of the gateway’s connector configuration.

The tailnet MCP endpoint forwards only the corporate MCP route, explicit organization connector routes, and their OAuth metadata. The shared gateway still validates every tool request. The tailnet endpoint excludes management paths, private identity fixtures, and the personal verification routes.

The Keycloak roster for Guild sign-in must allow the Guild client’s requested `offline_access` scope before the issuer changes. Verify that the admission scope, the connector grants, and the login permissions correspond to the intended Members. A verified roster and a working test account do not establish that an existing administrator can complete a real sign-in.

The hosted installation runs one shared Agent Gateway data plane. Retire inactive stand-alone gateway workloads after verifying that they have no running replicas. Compatibility Services that route to the shared data plane remain available while installations update their endpoint configuration.

The hosted installation can start with a fresh database and one explicitly seeded operator in Keycloak. The installation issuer configuration is local to that installation. Develop and production use Google. Existing Member and personal connection records are outside the reset.
