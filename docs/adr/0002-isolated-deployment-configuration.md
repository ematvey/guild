---
status: accepted
---

# Isolate the deployment and manage identity at deployment

Exercise the rewrite on a pinned Develop data clone in its own Kubernetes cluster. Real configuration shape and historical data are necessary to test authorization, recovery, and client compatibility. The hosted installation's mutable services, storage, credentials, and ingress have an installation boundary, so it can fail or roll back independently of Develop and production.

## Decision

- Give Guild, kagent, Hindsight, object storage, and the other backing services explicit installation-specific endpoints and storage identities. Copy Develop data into the hosted installation. Attach and restore it only on the hosted installation side. Keep secrets and installation manifests in deployment configuration.
- Set Guild OIDC issuer, client identifier, client secret, and public callback origin from deployment configuration. A partial OIDC configuration fails startup. Keep Work for Members and reduce Control Center to Guild product administration, including Members, Teams, Agent grants, Skills, Apps, registry approvals, and Activity.
- Use private operator access for kagent and other infrastructure dashboards. Keep public Guild ingress separate from infrastructure consoles and validate both the console shell and its backing API.
- Verify the running image and served Work and Control Center bundles, effective service endpoints and storage boundaries, and a real OIDC callback before treating a rollout as usable. Keep rollback inputs and test restoration against isolated scratch storage.

## Private installation identity

The hosted installation uses an installation-managed Keycloak realm for Member sign-in
and delegated access to shared infrastructure. Give Guild and the personal
OAuth broker their own confidential OIDC clients and exact callback URIs.
Keep realm administration on private operator access. Disable open
registration and restrict provisioning to approved Members.

An issuer cutover maps each verified Keycloak issuer and subject to the
existing Guild Member ID before enabling the new login. A matching email
alone cannot rebind a previously linked Member. Preserve Member roles, Team
memberships, Thread ownership, and connection ownership. Keep the prior
issuer configuration and binding snapshot for rollback. Before promotion,
verify successful login as an existing Member, access to the same Thread,
and rejection of an unprovisioned identity. Keep corporate pilot identity in
its own realm.

The private Keycloak realm has a persistent database and serves the same
issuer over Tailnet HTTPS and Kubernetes TLS. A binding dry run verified all
nine existing OIDC Member IDs and preserved both administrator roles. The
personal OAuth broker accepted Keycloak sign-in for an approved synthetic
Member and required approval for its first login. Guild's issuer changes
after a real administrator can sign in and the existing Member record is
verified.

## Pilot evidence and open work

The hosted installation is running separately with real OIDC sign-in, cloned data, and verified public bundles. Deployments verified independent effective endpoints and storage, private dashboard API access, and scratch restores of the Guild, Hindsight, and kagent databases. Changes `4b4bf495`, `794a8911`, and `f0c1c624` carry the deployment-owned OIDC and Control Center decisions. A successful restore on another host and a production promotion are separate gates.

See [deployment configuration](../deploy-nuances.md), [clients](../clients.md), and the [hosted deployment chart](../../deploy/kubernetes/kagent-poc/).
