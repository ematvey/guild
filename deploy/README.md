# Deploy — Guild server

Server-side installation: the Go server (`server/`, `Dockerfile.server`) on
Kubernetes, backed by PostgreSQL and S3-compatible object storage, with
Keycloak OIDC SSO, direct Substrate hosted execution, and Guild Gateway
model and MCP routing.

The chart and the install procedure live in
[`kubernetes/README.md`](kubernetes/README.md). This page is the short
version: image, rollout, first-run SSO setup, client publication, and smoke
tests.

## Build and roll

Follow the [server build and Helm rollout procedure](../docs/deploy-nuances.md#1-build-and-deploy-the-server).
`Dockerfile.server` embeds the Work SPA (`client/dist` at `/`) and Control
Center SPA (`controlcenter/dist` at `/control`) in the server image.

## Publish desktop clients

Use the [deployment release pairing procedure](../docs/clients.md#pairing-a-deployment-with-a-desktop-release)
to publish the exact matching desktop release on the installation.

## First-run SSO setup

Sign-in is SSO-only through Keycloak OIDC. Configure the Keycloak issuer,
client credentials, admin role (`guild-admin` by default), and group claim
(`groups` → Teams) in the deployment Secret and Helm values as described in
[`kubernetes/README.md`](kubernetes/README.md).

1. Open `https://guild.example.com` and sign in with a Keycloak account
   carrying the configured admin role (`guild-admin`). The first sign-in
   initializes the organization (`GUILD_ORG_NAME`) and grants Control Center
   access at `https://guild.example.com/control`.
2. Configure upstream LLM model providers, routes, quotas, and organization
   Integrations in Guild Gateway, and configure Harnesses, Profiles, and
   lifecycle hooks in Control Center.
3. In Control Center, verify the organization's default Thread Profile and
   default Routine Profile.

## Headless client smoke test

After signing in via Keycloak SSO in the browser, generate a pairing code in
**Settings → Connect desktop app** (`g1|https://guild.example.com|<secret>`),
then pair and run a turn from the Rust CLI workspace (`client/Cargo.toml`)
against a running desktop app or `guild-app-server daemon`:

```bash
cargo run --manifest-path client/Cargo.toml -p guild-app-server -- \
  login --code 'g1|https://guild.example.com|<secret>'
cargo run --manifest-path client/Cargo.toml -p guild-app-server -- \
  chat "hello"
```

The Thread's Profile model route selects the model.

## Registry smoke test

```bash
mkdir -p /tmp/demo-skill/deploy-check
printf -- '---\nname: deploy-check\ndescription: verify deploys\n---\nSteps.' > /tmp/demo-skill/deploy-check/SKILL.md

cargo run --manifest-path client/Cargo.toml -p guild-app-server -- \
  publish --kind skill --dir /tmp/demo-skill/deploy-check --version 1.0.0
# approve in Control Center, then:
cargo run --manifest-path client/Cargo.toml -p guild-app-server -- \
  install --slug deploy-check --project /tmp/demo-project
```

Routines — recurring cron schedules — are documented in [`docs/api.md`](../docs/api.md).

## Teardown

```bash
helm uninstall guild --kube-context "$context" --namespace "$namespace"
```
