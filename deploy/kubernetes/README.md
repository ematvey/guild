# Guild on Kubernetes

The chart in `guild` deploys the Go Guild server (`server/`), a stateless
memory-only Core NATS real-time bus (`guild-nats`), network policies, optional
S3-compatible object storage (`guild-objects` via RustFS), an optional Guild
Gateway pod set, Restate hosted execution, and a Substrate `WorkerPool` for
sandboxes.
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
| Hosted tool approval judge (optional) | `GUILD_APPROVAL_JUDGE_MODEL` (Guild Gateway model alias used in `approve_for_me` mode) |
| Worker tuning & telemetry overrides (optional) | `GUILD_EXEC_POLICY_RULES`, `GUILD_RESTATE_COLD_STATE_TTL`, `GUILD_SANDBOX_IDLE_TIMEOUT`, `OTEL_EXPORTER_OTLP_ENDPOINT`, `GUILD_OTLP_TRACE_USER_EMAIL` |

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
`model` for `GUILD_TITLE_MODEL_URL` and `GUILD_TITLE_MODEL`, which drive Thread
naming), `hostedFilesOrigin`, and `releaseRepository` as needed. Set
`GUILD_APPROVAL_JUDGE_MODEL` in `secretName` to the Guild Gateway model alias
for the hosted tool approval judge in `approve_for_me` mode. Set
`telemetry.collector` to the OpenTelemetry Collector service name.
`telemetry.captureContent` defaults to `true` (passing `GUILD_TRACE_PAYLOADS=1`
to both `guild` and `guild-worker`); set it to `false` to disable payload
capture (`GUILD_TRACE_PAYLOADS=0`).

Set `guild.replicas` (default `1`) to scale the Guild server horizontally with
a `RollingUpdate` rollout strategy.

### Core NATS

Guild uses stateless, memory-only Core NATS (no JetStream, no PVCs) as its
real-time bus (`GUILD_NATS_URL`) for change notifications (`guild.notify.*`),
live streaming and on-demand snapshots (`guild.live.*`), turn cancellation
(`guild.stop.*`), multi-replica paired-Machine presence and RPC
(`guild.machine.*`), and WebSocket ticket replay protection
(`guild.ws.ticket.used`).

| Value | Default | Purpose |
| --- | --- | --- |
| `nats.enabled` | `true` | Deploy the in-chart `guild-nats` StatefulSet, headless/client Services, and NetworkPolicy |
| `nats.image` | `nats:2.11-alpine` | Core NATS container image |
| `nats.replicas` | `1` | NATS node count (`1` for standalone; `3` forms a full-mesh cluster automatically via `guild-nats-headless` on port `6222`) |
| `nats.externalUrl` | empty | External Core NATS URL when `nats.enabled=false` (sets `GUILD_NATS_URL` on `guild`, `guild-worker`, and `guild-gateway`) |
| `nats.resources` | requests `50m/64Mi`, limits `250m/256Mi` | CPU and memory per NATS Pod |

### Restate hosted execution

Install the [Restate Kubernetes Operator](https://github.com/restatedev/restate-operator)
before enabling hosted execution.

```sh
helm install restate-operator oci://ghcr.io/restatedev/restate-operator-helm \
  --namespace restate-operator --create-namespace
```

Set `restate.enabled=true` and supply published worker and Gateway image
references. The chart defines a persistent `RestateCluster` and a
`RestateDeployment` for `guild-worker`. The operator creates the Restate
Service in a namespace named by `restate.clusterName`. Use a distinct cluster
name per installation.

| Value | Default | Purpose |
| --- | --- | --- |
| `restate.clusterName` | `guild-restate` | Cluster resource name and operator-managed namespace |
| `restate.image`, `restate.replicas` | `docker.io/restatedev/restate:1.8.0`, `1` | Restate server image and node count |
| `restate.storageSize`, `restate.storageClassName` | `10Gi`, empty | Persistent volume size and StorageClass. Empty uses the cluster default. |
| `restate.partitions` | `4` | Partition count applied when a new cluster is provisioned (`default-num-partitions`) |
| `restate.memory.*` | `256 MiB` RocksDB, `16 MiB` record cache, `128 MiB` invoker, `32 MiB` data service, `64 MiB` query engine | Restate internal memory budgets in `config.toml` |
| `restate.resources` | requests `100m/256Mi`, limits `1000m/1Gi` | Restate server CPU and memory per Pod |
| `restate.retention.{journal,idempotency,workflow}` | `1h` each | Restate defaults for journal, idempotency, and workflow completion retention |
| `restate.worker.image`, `restate.worker.replicas` | empty, `1` | Worker image and replicas per active revision |
| `restate.worker.port`, `restate.worker.internalPort` | `9080`, `9081` | SDK port and local healthcheck port |
| `restate.worker.resources` | requests `250m/256Mi`, limits `2000m/2Gi` | Worker CPU and memory per Pod |
| `restate.worker.extraEgress` | empty | NetworkPolicy rules for installation-specific services |

Update the worker image to an immutable tag or digest. The operator registers
an immutable Service per revision, routes new invocations to the new
revision, and drains in-flight invocations on the revision that started them.
The Guild HTTP and WebSocket Deployment rolls independently. Restate
retention applies to completed invocations. `ChatSession` evicts idle
working state after 24 hours by default.

The worker reads the database and S3 keys from `secretName`. Set
`GUILD_INTERNAL_KEY` there to configure the worker/server key separately
from `GUILD_GATEWAY_INTERNAL_KEY`. Both components otherwise use the Gateway
internal key for worker/server traffic. With an externally managed Gateway,
set `GUILD_GATEWAY_URL` and `GUILD_GATEWAY_INTERNAL_KEY` in `secretName`
and allow worker egress to that service. Add PostgreSQL and S3 destination
rules to `restate.worker.extraEgress` when they run outside the chart's
default pod selectors.

See [image builds](../../docs/deploy-nuances.md#hosted-execution-images) for
worker and sandbox build commands.

### Substrate

Set `substrate.enabled=true` to connect Guild to Agent Substrate. The chart
projects Substrate credentials into the worker and permits egress to the
Substrate API and router.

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
| `substrate.sandboxImage` | empty | Built-in sandbox image, passed to `guild-worker` as `GUILD_SANDBOX_IMAGE` when `substrate.enabled=true` |
| `substrate.defaultModelRoute` | empty | Default Guild Gateway model route |

The worker uses the projected pod identity certificate and service CA to
reach `ate-api-server` and `atenet-router`. The WorkerPool pulls the image
selected by `substrate.sandboxImage`.

### Guild Gateway

Set `gateway.enabled=true` and `gateway.image` to deploy the Guild Gateway pod
set and its Service (`guild-gateway`, port `8081`). Guild Gateway owns the
credential vault, Integrations, Hosted LLM Gateway, and MCP routing.

Configure the Gateway Secret named by `gateway.secretName` (default
`guild-gateway`) with `GUILD_GATEWAY_MASTER_KEY_HEX`,
`GUILD_GATEWAY_INTERNAL_KEY`, and the PostgreSQL connection
(`GUILD_GATEWAY_DATABASE_URL` or `GUILD_DATABASE_URL`). The Guild server reads
only `GUILD_GATEWAY_INTERNAL_KEY` from that Secret.

The Gateway uses `GUILD_SERVER_INTERNAL_URL` and `GUILD_INTERNAL_KEY` to reach
the Guild server internal MCP routes for `/mcp` Guild tools and Skills. The
chart sets `GUILD_SERVER_INTERNAL_URL` to the in-cluster Guild Service and
mounts optional `GUILD_INTERNAL_KEY` from `secretName`. When
`GUILD_INTERNAL_KEY` is unset, the Gateway uses `GUILD_GATEWAY_INTERNAL_KEY`.
Set `GUILD_INTERNAL_KEY` in `secretName` when the server and worker use a key
separate from the Gateway key.

| Value | Default | Purpose |
| --- | --- | --- |
| `gateway.enabled` | `false` | Deploy the Guild Gateway Service, Deployment, and egress NetworkPolicy |
| `gateway.image` | empty | Guild Gateway container image reference |
| `gateway.replicas` | `1` | Guild Gateway replica count |
| `gateway.secretName` | `guild-gateway` | Secret holding Gateway database, master key, and internal keys |
| `gateway.serverInternalUrl` | `http://guild.<namespace>.svc.cluster.local:8080` | Guild server internal base URL for `/mcp` Guild tools and Skills |
| `gateway.oidcIssuer`, `gateway.oidcJwksUrl` | empty | OIDC issuer and JWKS URL for external MCP caller authentication |
| `gateway.allowPrivateMcp`, `gateway.allowedHosts` | `true`, empty | Upstream MCP URL policy |
| `gateway.extraEgress` | `[]` | Additional Gateway egress NetworkPolicy rules |

The chart sets the Gateway OIDC, Actor JWT, MCP, and public origin environment
variables from these values and from `publicOrigin`.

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
confirm a hosted Turn uses the configured Profile. Check that
`RestateCluster` and `RestateDeployment` report readiness and that the worker
revision registers before exercising a hosted Turn. When
`gateway.enabled=true`, also check `deploy/guild-gateway`. When
`substrate.enabled=true`, check that the configured `WorkerPool` is ready.

## Recover an interrupted hosted Turn

Restate resumes durable invocations from their journals after a worker
restart. A cold `ChatSession` hydrates active model context from PostgreSQL
`thread_events`, including the latest compaction anchor. During streaming,
server replicas fetch the accumulated volatile text and thinking prefix on
demand via Core NATS Request-Reply (`guild.live.<chat_id>.snapshot`) on
connect, reconnect, or sequence gap.

Sandbox `Exec` records live on the Actor volume under `/data/.idem/`.
Replaying an operation with the same key returns the recorded result when it
is complete. If the stored outcome is indeterminate, execution fails closed.

## Hosted attachment files

The worker hydrates authorized Thread attachments from S3-compatible storage
and stages them into the sandbox when a Turn needs them. Sandbox file and
artifact operations use `SandboxService` over `atenet-router`.
