---
status: accepted
---

# Keep operator access private and gate the cutover

The isolated experiment uses a Develop data and configuration clone, separate backing services, and a public Guild origin protected by the configured identity provider. Keep kagent administration on a tailnet-only endpoint. Allow the dashboard workload to reach its controller on the controller API port. The controller, object store, signer and private MCP listeners use internal access rules.

Keep fixture Agents, mock tools, credentials, and deployment addresses in installation-owned configuration. The product repository holds generic deployment artifacts. Save the gateway topology, workload bindings, upstream image references and patches, and restoration procedures as part of the operating configuration. Protect snapshots and secrets at rest. When a ServiceAccount is recreated, re-render gateway policy with its current UID and issuer keys before allowing it to call tools.

## Release and rollback gates

- Keep the draft PR into Develop reviewable. Pin runtime and connector inputs, validate the Helm render and migrations, run local regression checks, and verify the ready image and public frontend bundles. Installing a new configuration and merging code are separate decisions.
- Restore Guild, kagent and Hindsight data into isolated targets and compare durable identifiers, counts and fingerprints. Check object references, approved connector bundles, scopes, and the service-specific recovery procedure. Verify signing material through a constrained challenge. Leave the active deployment available during the rehearsal.
- Prove cross-client catalog and principal parity, a delegated read, and an approved test write on the same shared MCP service before switching the normal Guild Agent bindings. Verify denied requests, stale grants and revisions, changed arguments, receipt replay, attribution and client-facing approval behavior. Keep the current broker available until those gates pass.
- Treat a tool dispatch with an uncertain outcome as a reconciliation case. The rollback must preserve receipts, prevent repeat dispatch, and leave linked Tasks observable. An image or config rollback must also preserve each data store and credential boundary.

## Experimental evidence and gaps

The isolated release passed public HTTPS and OIDC login, a browser check for the reduced administration surface, and a private kagent dashboard test covering the actual Agents, Models, MCP servers, Namespaces and Sessions APIs. The dashboard needed a network-policy rule for the UI pods to reach the controller. Verified scratch restores covered all three PostgreSQL stores and existing integration configuration, encrypted credentials, grants and bundle fingerprints. The encrypted connector topology snapshot covers the shared listener and its identity resources. A scratch signer reconstructed on the installation host signed the same challenge and denied unauthorized identities and scopes. A different-host restore, a cross-client test write and normal broker cutover remain open.

[Deployment procedure](../deploy-nuances.md) · [Helm chart procedure](../../deploy/kubernetes/README.md)

## Shared gateway deployment

Operate one Agent Gateway deployment in the experiment with a private admin
interface. Bind the model and MCP callers to the appropriate listeners or
routes. Preserve route-level identity checks and network isolation when
consolidating. Verify model routing, shared and personal tool access, and
approval behavior before removing redundant gateway workloads. Use the
[shared gateway acceptance criteria](0005-direct-corporate-mcp.md#acceptance-criteria)
to verify that Guild can operate as a kagent client.
