# Guild on Kubernetes

The chart in `kagent-poc` deploys Guild and its network policies. It can provision ClickHouse and S3-compatible object storage. Provision PostgreSQL, kagent with its durable database and Substrate workers, Hindsight, and agentgateway in the installation before deploying Guild. Use separate databases and buckets for each installation.

## Configuration

Build the Guild image from the repository root with `Dockerfile.server-ts`. Publish it to the installation's registry or load it onto the Kubernetes nodes. Set the image reference in the installation's Helm values under `image`.

Set `secretName` to the Kubernetes Secret in the release namespace that holds the Guild environment. Keep the Secret and installation values with the deployment. Set the following values in the Secret as applicable.

| Configuration | Environment |
| --- | --- |
| Platform database and encryption key | `GUILD_DATABASE_URL`, `GUILD_MASTER_KEY_HEX` |
| ClickHouse | `GUILD_CLICKHOUSE_URL`, `GUILD_CLICKHOUSE_DATABASE`, `GUILD_CLICKHOUSE_USER`, `GUILD_CLICKHOUSE_PASSWORD` |
| Object storage | `GUILD_S3_URL`, `GUILD_S3_BUCKET`, `GUILD_S3_ACCESS_KEY_ID`, `GUILD_S3_SECRET_ACCESS_KEY` |
| OIDC | `GUILD_OIDC_ISSUER`, `GUILD_OIDC_CLIENT_ID`, `GUILD_OIDC_CLIENT_SECRET` |
| Hosted Agents | `GUILD_KAGENT_PERSONAL_AGENT` and optional `GUILD_KAGENT_AGENTS` mappings |

Set `kagentNamespace` and `substrateNamespace` to the namespaces serving this installation. The chart expects the Hindsight service at `http://hindsight:8888` in the Guild namespace. Configure Agent templates, model routes, and MCP routes on kagent and agentgateway. Set `data.enabled=false` when the installation provides its own ClickHouse and S3 services.

For HTTPS behind a proxy, set `publicOrigin` to the external origin. OIDC providers must register that origin followed by `/api/v1/auth/oidc/callback`. Use `oidcEgress` to permit the required IdP routes through the Guild egress policy.

## Apply and verify

```bash
helm upgrade --install guild deploy/kubernetes/kagent-poc \
  --kube-context "$context" --namespace "$namespace" --create-namespace \
  -f "$values" --wait --timeout 10m
kubectl --context "$context" -n "$namespace" rollout status deploy/guild
curl -fsS "$BASE/api/v1/health"
```

Verify the returned commit and version, load Work and Control Center, and confirm a hosted turn reaches the configured kagent Agent. For OIDC installations, complete a sign-in through the external origin before opening access.

## Recover a crashed hosted Session

kagent stores the Task outcome and owns recovery. If a Task remains `WORKING` after its Substrate Actor crashes, invoke `kagent.api.v1.SessionService/RevertSession` with the linked Session ID using a principal authorized to update that Session. This asks kagent to restore its last snapshot and settle interrupted work without resending the turn. Re-read the original Task before sending another turn. A worker Pod replacement by itself leaves the Task's recorded state intact. If turns in the reverted Session fail at the model transport, start a new Guild Thread for a fresh kagent Session and keep the original Thread as the record of the interrupted work.

## Hosted Attachment files

Use an Agent egress policy for the private file gateway origin. The policy
replaces the placeholder `Authorization` header with an Actor JWT carrying
`guild-hosted-files` and `kagent-agent-info`. The gateway forwards only the
hosted file routes to Guild. Set the same origin in the AgentTemplate's file
instructions. The packaged `guild-files` helper is available at
`/api/v1/internal/hosted-files/helper` during an active hosted Turn.

The helper's `stage` command prints the current file paths under
`/tmp/attachments/<command>/<attachment>/`. Use `list` to discover Thread
attachments, `fetch ATTACHMENT_ID` to retrieve one, and `send PATH` to attach
a file from the workspace or the current staging directory. Include the
gateway origin as the first helper argument. Agent instructions tell the
Agent to stage its current files before using them.
