# Guild on Kubernetes

The chart in `guild` deploys the Go Guild server (`server/`), its network
policies, optional managed-agent kagent and Agent Gateway capability bindings,
and optional S3-compatible object storage (`guild-objects` via RustFS).
Provision PostgreSQL (Guild's sole database), kagent with its durable database
and Substrate workers, Hindsight, Keycloak OIDC, and Agent Gateway in the
installation before deploying Guild. Use separate databases and buckets for
each installation.

## Configuration

Build the Guild image from the repository root with `Dockerfile.server`.
Publish it to the installation's registry or load it onto the Kubernetes nodes.
Set the image reference in the installation's Helm values under `image`.

Set `secretName` to the Kubernetes Secret in the release namespace that holds
the Guild environment. Keep the Secret and installation values with the
deployment. Set the following values in the Secret as applicable.

| Configuration | Environment |
| --- | --- |
| Platform database and encryption key | `GUILD_DATABASE_URL`, `GUILD_MASTER_KEY_HEX` |
| Object storage | `GUILD_S3_URL`, `GUILD_S3_BUCKET`, `GUILD_S3_ACCESS_KEY_ID`, `GUILD_S3_SECRET_ACCESS_KEY` |
| Keycloak OIDC | `GUILD_OIDC_ISSUER`, `GUILD_OIDC_CLIENT_ID`, `GUILD_OIDC_CLIENT_SECRET` |
| Hosted Agents | `GUILD_KAGENT_PERSONAL_AGENT` and optional `GUILD_KAGENT_AGENTS` mappings |
| Corporate MCP exchange (optional) | `GUILD_CORPORATE_MCP_AUDIENCE`, `GUILD_CORPORATE_MCP_GATEWAY_KEY`, `GUILD_CORPORATE_MCP_SCOPE`, `GUILD_MCP_GATEWAY_URL` |

Set `kagentNamespace` and `substrateNamespace` to the namespaces serving this
installation. Configure Agent templates, `ModelConfig` routes, and MCP routes
on kagent and Agent Gateway, and configure Hindsight behind Agent Gateway for
harness memory hooks. Set `data.enabled=false` when the installation provides
its own S3-compatible object storage service.

Configure `orgName` and `oidc` (`rolesClaim`, `adminRole` defaulting to
`guild-admin`, and `groupsClaim` defaulting to `groups`) in Helm values to map
Keycloak roles and groups onto Guild admin access and Teams. First sign-in with
a Keycloak account carrying the configured admin role initializes the
organization and grants Control Center access.

For HTTPS behind a proxy, set `publicOrigin` to the external origin. Register
that origin followed by `/api/v1/auth/oidc/callback` in Keycloak. Use
`oidcEgress` to permit the required IdP routes through the Guild egress policy.

## Apply and verify

```bash
helm upgrade --install guild deploy/kubernetes/guild \
  --kube-context "$context" --namespace "$namespace" --create-namespace \
  -f "$values" --wait --timeout 10m
kubectl --context "$context" -n "$namespace" rollout status deploy/guild
curl -fsS "$BASE/api/v1/health"
```

Verify the returned commit and version, load Work (`/`) and Control Center
(`/control`), complete a Keycloak sign-in through the external origin, and
confirm a hosted turn reaches the configured kagent Agent.

## Recover a crashed hosted Session

kagent stores the Task outcome and owns recovery. If a Task remains `WORKING`
after its Substrate Actor crashes, invoke
`kagent.api.v1.SessionService/RevertSession` with the linked Session ID using a
principal authorized to update that Session. This asks kagent to restore its
last snapshot and settle interrupted work without resending the turn. Re-read
the original Task before sending another turn. A worker Pod replacement by
itself leaves the Task's recorded state intact. If turns in the reverted
Session fail at the model transport, start a new Guild Thread for a fresh
kagent Session and keep the original Thread as the record of the interrupted
work.

## Hosted Attachment files

Use an Agent egress policy for the private file gateway origin (provisioned
automatically when `managedAgent.enabled` and `managedAgent.gateway.name` are
set). The policy replaces the placeholder `Authorization` header with an Actor
JWT carrying `guild-hosted-files` and `kagent-agent-info`. The gateway forwards
only the hosted file routes to Guild. Set the same origin in the
`AgentTemplate`'s file instructions. The packaged `guild-files` helper is
available at `/api/v1/internal/hosted-files/helper` during an active hosted
Turn.

The helper's `stage` command prints the current file paths under
`/tmp/attachments/<command>/<attachment>/`. Use `list` to discover Thread
attachments, `fetch ATTACHMENT_ID` to retrieve one, and `send PATH` to attach
a file from the workspace or the current staging directory. Include the gateway
origin as the first helper argument. Agent instructions tell the Agent to stage
its current files before using them.
