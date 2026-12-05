---
status: accepted
---

# Isolate the experiment and manage identity at deployment

Exercise the rewrite on a pinned Develop data clone in its own Kubernetes cluster. Real configuration shape and historical data are necessary to test authorization, recovery, and client compatibility. The experiment's mutable services, storage, credentials, and ingress have an installation boundary, so it can fail or roll back independently of Develop and production.

## Decision

- Give Guild, kagent, Hindsight, object storage, and the other backing services explicit experiment-local endpoints and storage identities. Copy Develop data into the experiment. Attach and restore it only on the experiment side. Keep secrets and installation manifests in deployment configuration.
- Set Guild OIDC issuer, client identifier, client secret, and public callback origin from deployment configuration. A partial OIDC configuration fails startup. Keep Work for Members and reduce Control Center to Guild product administration, including Members, Teams, Agent grants, Skills, Apps, registry approvals, and Activity.
- Use private operator access for kagent and other infrastructure dashboards. Keep public Guild ingress separate from infrastructure consoles and validate both the console shell and its backing API.
- Verify the running image and served Work and Control Center bundles, effective service endpoints and storage boundaries, and a real OIDC callback before treating a rollout as usable. Keep rollback inputs and test restoration against isolated scratch storage.

## Pilot evidence and open work

The experiment is running separately with real OIDC sign-in, cloned data, and verified public bundles. Deployments verified independent effective endpoints and storage, private dashboard API access, and scratch restores of the Guild, Hindsight, and kagent databases. Changes `4b4bf495`, `794a8911`, and `f0c1c624` carry the deployment-owned OIDC and Control Center decisions. A successful restore on another host and a production promotion are separate gates.

See [deployment configuration](../deploy-nuances.md), [clients](../clients.md), and the [experiment chart](../../deploy/kubernetes/kagent-poc/).
