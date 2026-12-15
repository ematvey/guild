# Guild on Kubernetes

The chart in `guild` deploys the Go Guild server (`server/`), its network
policies, optional S3-compatible object storage (`guild-objects` via RustFS),
an optional Guild Gateway pod set, and an optional Substrate `WorkerPool`.
Provision PostgreSQL (Guild's sole database), Keycloak OIDC, and optional
Substrate services (`ate-system`) in the installation before deploying Guild.
Use separate databases and buckets for each installation.

## Configuration

Build the Guild image from the repository root with `Dockerfile.server`.
Publish it to the installation's registry or load it onto the Kubernetes nodes.
Set the image reference in the installation's Helm values under `image`.

Set `secretName` to the Kubernetes Secret in the release namespace that holds
the Guild environment. Keep the Secret and installation values with the
deployment. Set the following values in the Secret as applicable.

| Configuration | Environment |
| --- | --- |
| Platform database and secrets | `GUILD_DATABASE_URL`, `GUILD_MASTER_KEY_HEX`, `GUILD_JWT_SECRET` |
| Object storage | `GUILD_S3_URL`, `GUILD_S3_BUCKET`, `GUILD_S3_ACCESS_KEY_ID`, `GUILD_S3_SECRET_ACCESS_KEY` |
| Keycloak OIDC | `GUILD_OIDC_ISSUER`, `GUILD_OIDC_CLIENT_ID`, `GUILD_OIDC_CLIENT_SECRET` |
| Corporate MCP exchange (optional) | `GUILD_CORPORATE_MCP_AUDIENCE`, `GUILD_CORPORATE_MCP_GATEWAY_KEY`, `GUILD_CORPORATE_MCP_SCOPE`, `GUILD_MCP_GATEWAY_URL` |
| Corporate MCP approvals (optional) | `GUILD_CORPORATE_APPROVAL_ORIGIN`, `GUILD_CORPORATE_APPROVAL_KEY`, `GUILD_CORPORATE_APPROVAL_TOOLS` |

Set `data.enabled=false` when the installation provides its own S3-compatible
object storage service. When `data.enabled=true`, the chart deploys
`guild-objects` and reads its access key and secret from `data.secretName`
(default `secretName`).

Set `orgName` and `oidc` (`rolesClaim`, `adminRole` defaulting to
`guild-admin`, and `groupsClaim` defaulting to `groups`) in Helm values to map
Keycloak roles and groups onto Guild admin access and Teams. First sign-in with
a Keycloak account carrying the configured admin role initializes the
organization and grants Control Center access.

For HTTPS behind a proxy, set `publicOrigin` to the external origin. Register
that origin followed by `/api/v1/auth/oidc/callback` in Keycloak. Use
`oidcEgress` to permit the required IdP routes through the Guild egress policy.
Use `hostAliases` for private installation service names.

Set `remoteImages` (`auto`, `click`, or `never`), `titleModel` (`url` and
`model`), `hostedFilesOrigin`, and `releaseRepository` as needed. Set
`telemetry.collector` to the OpenTelemetry Collector service name and
`telemetry.captureContent` to control payload capture.

### Substrate

Set `substrate.enabled=true` to connect Guild to Agent Substrate. The chart
sets these values on the server and permits egress to the Substrate services:

| Value | Default | Purpose |
| --- | --- | --- |
| `substrate.namespace` | `ate-system` | Namespace of the Substrate services |
| `substrate.apiAddr` | `dns:///api.ate-system.svc:443` | `ate-api-server` control address |
| `substrate.routerAddr` | `atenet-router.ate-system.svc:443` | `atenet-router` gRPC address |
| `substrate.atespace` | `guild` | Substrate atespace for Guild Actors |
| `substrate.actorJwtIssuer` | `https://idp.ate-system.svc` | Actor JWT issuer |
| `substrate.actorJwtJwksUrl` | `https://idp.ate-system.svc/openid/v1/jwks` | Actor JWT JWKS URL |
| `substrate.actorJwtControlAudience` | `guild-control` | Audience for Guild Server callbacks |
| `substrate.actorJwtGatewayAudience` | `guild-gateway` | Audience for Guild Gateway calls |
| `substrate.workerPool.enabled` | `true` | Create the Substrate `WorkerPool` |
| `substrate.workerPool.name` | `guild-default` | WorkerPool name |
| `substrate.workerPool.namespace` | release namespace | WorkerPool namespace |
| `substrate.harnesses.generalImage` | empty | Built-in general Harness image |
| `substrate.harnesses.primeImage` | empty | Built-in Prime Harness image |
| `substrate.defaultModelRoute` | empty | Default Guild Gateway model route |

The chart projects the Substrate pod identity certificate and service CA into
the server and gateway pods. It also sets the internal server and gateway host
and port values used by Actors.

### Guild Gateway

Set `gateway.enabled=true` and `gateway.image` to deploy the Guild Gateway pod
set and its Service (`guild-gateway`, port `8081`). Guild Gateway owns the
credential vault, Integrations, Hosted LLM Gateway, and MCP routing.

Configure the Gateway Secret named by `gateway.secretName` (default
`guild-gateway`) with `GUILD_GATEWAY_MASTER_KEY_HEX`,
`GUILD_GATEWAY_INTERNAL_KEY`, and the PostgreSQL connection
(`GUILD_GATEWAY_DATABASE_URL` or `GUILD_DATABASE_URL`). The Guild server reads
only `GUILD_GATEWAY_INTERNAL_KEY` from that Secret.

Set `gateway.replicas`, `gateway.oidcIssuer`, `gateway.oidcJwksUrl`,
`gateway.allowPrivateMcp`, `gateway.allowedHosts`, and `gateway.extraEgress`
as needed. The chart sets the Gateway OIDC, Actor JWT, MCP, and public origin
environment variables from these values and from `publicOrigin`.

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
confirm a hosted Turn reaches the configured Profile and Harness. When
`gateway.enabled=true`, also check `deploy/guild-gateway`. When
`substrate.enabled=true`, check that the configured `WorkerPool` is ready.

## Recover an interrupted hosted Turn

Guild Runtime owns Turn recovery. On server restart, it reattaches running
Turns with `resume_after_seq`, fails orphaned subagents, restores queued Turns,
and restores idle-suspension timers. A Harness Actor that crashes mid-turn
fails closed with `turn_interrupted_by_restart` and does not replay
side-effecting tool calls. Send another Turn in the same Thread to continue.
Thread history remains in PostgreSQL.

## Hosted attachment files

Hosted Actors reach Thread attachments through
`/api/v1/internal/hosted-files` with an Actor JWT for the configured control
audience (`guild-control` by default). Guild verifies the active
`actor_bindings` row and Thread/Turn ownership on every call.

- `GET /api/v1/internal/hosted-files` lists Thread attachments with download
  URLs and the current Turn's upload URL.
- `GET /api/v1/internal/hosted-files/{id}` downloads one attachment.
- `POST /api/v1/internal/hosted-files/{commandId}` stages an output file for
  the active Turn.

Set `hostedFilesOrigin` when Actors reach this route through a separate
internal origin. Otherwise Guild uses its self base URL.
