# Guild — deploy nuances

Build, deploy, and verify Guild on Kubernetes. See [desktop client releases](clients.md)
and the [Helm install guide](../deploy/kubernetes/README.md).

## 0. Backing services

The installation supplies PostgreSQL and S3-compatible object storage. PostgreSQL
is Guild's sole database for conversations, Routines, Skills `read_stats`, Usage
token aggregates, and Activity conversation totals. Use the installation's values
and Secrets to configure service endpoints and credentials as described in the
Helm install guide.

Telemetry is always enabled. Guild proxies browser telemetry through the server:
`POST /faro/collect` forwards to `GUILD_FARO_URL` (an empty value accepts and
drops payloads with HTTP 202).

Set `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`) to
the installation’s OpenTelemetry Collector URL. Guild exports Run spans over
OTLP/HTTP JSON under the `guild.genai` instrumentation scope. The Collector
routes traces and holds backend credentials. `GUILD_TRACE_PAYLOADS=0` disables
content capture on Guild spans. GenAI traces include the originating
member's email as `user.email` by default. Set `GUILD_OTLP_TRACE_USER_EMAIL=0`
in the installation Secret to omit it. The member UUID remains `user.id`.
Internal root Runs carry neither member attribute.

Member personal MCP browser authorization uses the public HTTPS origin from
`GUILD_API_URL` for its callback at `/api/v1/mcp/oauth/callback`. The Helm chart
derives that origin from `publicOrigin`.

Tests use isolated databases and buckets on the configured test services.
Override endpoints via `GUILD_TEST_PG_URL` and `GUILD_TEST_S3_URL`. Supply test
credentials through the environment or the gitignored `test.env` at the
repository root.

---

## Agent execution and memory

Hosted execution connects directly to Agent Substrate. Set the chart's
`substrate.*` values (or the matching server environment variables) to point at
the installation's Substrate services:

- `GUILD_SUBSTRATE_API_ADDR` and `GUILD_SUBSTRATE_ROUTER_ADDR` name
  `ate-api-server` and `atenet-router`.
- `GUILD_SUBSTRATE_ATESPACE`, `GUILD_SUBSTRATE_WORKER_POOL`, and
  `GUILD_SUBSTRATE_WORKER_POOL_NS` select the atespace and WorkerPool.
- `GUILD_SUBSTRATE_CLIENT_CERT_FILE` and `GUILD_SUBSTRATE_SERVER_CA_FILE`
  name the projected pod identity certificate and service CA.
- `GUILD_ACTOR_JWT_ISSUER`, `GUILD_ACTOR_JWT_JWKS_URL`,
  `GUILD_ACTOR_JWT_CA_FILE`, and `GUILD_ACTOR_JWT_CONTROL_AUDIENCE` configure
  Actor JWT verification.
- `GUILD_HARNESS_GENERAL_IMAGE`, `GUILD_HARNESS_PRIME_IMAGE`, and
  `GUILD_DEFAULT_MODEL_ROUTE` seed the built-in Harnesses and default model
  route.

Guild Server provisions each hosted Thread or subagent as an isolated Substrate
Actor, persists its binding in PostgreSQL `actor_bindings`, and streams
execution over `HarnessService`. Harnesses and Profiles live in PostgreSQL and
are managed in Control Center. A Profile selects the Harness, model route (or
inherits the organization's default Guild Gateway route), prompt, tool policy,
egress profile, lifecycle hooks, subagent policy, and allowed roles. Control
Center designates separate default Thread and Routine Profiles.

Memory recall and retention use generic MCP lifecycle hooks configured on a
Profile or inherited from the organization (`on_session_start`, `before_turn`,
`after_turn`, `on_subagent_complete`, `on_session_end`). Guild invokes each hook
directly as an MCP tool call with verified Org, Profile, and Member principal
headers. Any compatible MCP endpoint works; Guild has no memory-vendor code.

Set `GUILD_TITLE_MODEL_URL` and `GUILD_TITLE_MODEL` to name new Threads through
an OpenAI-compatible chat-completions endpoint and a gateway model alias. The
same endpoint and alias serve the hosted tool approval judge in `approve_for_me`
mode. Leave both unset to derive titles from the first nonblank message and ask
the Member when a tool decision needs a judge.

## Guild Gateway and internal routes

Guild Gateway owns upstream LLM routing, spend tracking, quotas, credential
vaulting, Integrations, and external MCP routing. Enable it with
`gateway.enabled` and `gateway.image`, and configure its Secret as described in
the [Helm guide](../deploy/kubernetes/README.md).

Set `GUILD_CORPORATE_MCP_AUDIENCE` (and optional `GUILD_CORPORATE_MCP_SCOPE`)
with the deployment's OIDC settings so Control Center can discover tools on
organization MCP endpoints during Integration configuration. Actor tool calls
authenticate through Substrate Actor JWTs resolved at Guild Gateway.

For corporate Actor MCP exchange, set `GUILD_CORPORATE_MCP_AUDIENCE` and
`GUILD_CORPORATE_MCP_GATEWAY_KEY` with the deployment's OIDC settings. Use a
base64url gateway key generated from at least 32 random bytes. Set
`GUILD_CORPORATE_MCP_SCOPE` when the issuer requires a scope to select the
resource audience. The issuer must support standard RFC 8693 token exchange for
the configured Guild OAuth client and issue MCP-only bearer tokens with at most
five minutes remaining. Keep the key in the installation Secret and the private
Actor ingress configuration.

Set `GUILD_MCP_GATEWAY_URL` to the internal Guild Gateway origin used to route
organization MCP discovery/calls and App data function calls. The chart sets
`GUILD_GATEWAY_URL` and `GUILD_GATEWAY_INTERNAL_KEY` on the server when
`gateway.enabled=true`.

Guild Server exposes internal capability routes for hosted Actors:

- `/api/v1/internal/machine-tools` and
  `/api/v1/internal/machine-tools-write` serve paired-Machine
  `project_status`, `project_read`, `project_write`, `project_edit`, and
  `project_exec` tools. `project_exec` requires `GUILD_ALLOW_SHELL_TOOLS=1`.
- `/api/v1/internal/guild-tools` serves `thread_history`, `thread_search`, App
  authoring/sharing/execution tools, and Skill tools.
- `/api/v1/internal/personal-mcp` serves the member-filtered aggregation of the
  active Member's personal MCP connections.
- `/api/v1/internal/hosted-files` serves Thread attachment listing, download,
  and Agent output staging.

Each route verifies the Substrate ES256 Actor JWT for the configured control
audience (`guild-control` by default) and the active `actor_bindings` row.
Guild verifies the Actor's current Thread and Turn on every internal capability
call. Set `GUILD_HOSTED_FILES_ORIGIN` when Actors reach hosted files through a
separate internal origin.

## OIDC sign-in (Keycloak SSO)

Sign-in is SSO-only through Keycloak OIDC. Configure these environment variables
on the server (with client secret supplied from the installation Secret):

| Variable | Helm value | Default | Purpose |
| --- | --- | --- | --- |
| `GUILD_OIDC_ISSUER` | Secret | Required | Keycloak OIDC issuer URL (HTTPS, or loopback HTTP for local development) |
| `GUILD_OIDC_CLIENT_ID` | Secret | Required | Keycloak OAuth client ID |
| `GUILD_OIDC_CLIENT_SECRET` | Secret | Required | Keycloak OAuth client secret |
| `GUILD_ORG_NAME` | `orgName` | `Guild` | Initial organization display name created on first SSO sign-in |
| `GUILD_OIDC_ROLES_CLAIM` | `oidc.rolesClaim` | `realm_access.roles` | Dot-separated claim path for Keycloak roles |
| `GUILD_OIDC_ADMIN_ROLE` | `oidc.adminRole` | `guild-admin` | Keycloak role granting Guild `admin` access |
| `GUILD_OIDC_GROUPS_CLAIM` | `oidc.groupsClaim` | `groups` | Keycloak claim synced to Guild `teams` and `team_members` |

Register `/api/v1/auth/oidc/callback` at the public origin configured by
`GUILD_API_URL`. Keycloak must issue both a refresh token and a usable signed ID
token; Guild verifies both before creating an identity link or issuing a Guild
session.

## Installation origin

Set `publicOrigin` in the hosted deployment chart to the HTTPS origin served by
the deployment's reverse proxy. The proxy forwards HTTP and WebSocket traffic to
the Guild Service. OIDC callbacks and browser sign-in use the same origin.
Register its callback with Keycloak.

Each hosted installation uses its own PostgreSQL database, S3-compatible object
storage, Substrate atespace, and Guild Gateway encryption key. When importing an
installation, copy PostgreSQL records and referenced object data, carry over the
source `GUILD_MASTER_KEY_HEX` and Gateway encryption key for encrypted records,
configure a new `GUILD_JWT_SECRET`, and point service URLs at the target
installation.

## Remote images

Set `GUILD_REMOTE_IMAGES` (or Helm `remoteImages`) to `auto`, `click`, or
`never`. The default is `auto`. Control Center can persist an organization-level
override via `PUT /api/v1/org/remote-images`; saved organization policy is
preserved over the deployment default.

## 1. Build and deploy the server

### Production release precondition

Do not deploy to production from a local checkout or a development branch.

A production deployment requires this exact sequence:

1. Publish the stable signed desktop release for all four platforms.
2. Read the stable version and exact source commit from `release.json`.
3. Build the server, gateway, and harness images from that source commit.
4. Push the images to the installation registry. Push each harness image to the
   Substrate actor registry and verify that its digest resolves there.
5. Stamp the server with that stable version and source commit.
6. Verify `/api/v1/health` and `/api/v1/updates/latest.json` after rollout.
7. Submit one test turn and verify that the actor starts.

Never deploy a preview version, a branch-launched `-dev` image, or a local
image to production. A `204` from `/api/v1/updates/latest.json` means the
desktop release is missing or incompatible. Roll back the deployment.

`Dockerfile.server` compiles the static Go server binary (`guild-server`) and
embeds the Work SPA (`client/dist`) and Control Center SPA
(`controlcenter/dist`). The server serves Work at `/` and Control Center at
`/control`. For local builds, run `npm run build --workspace client`,
`npm run build:control`, and `(cd server && go build ./cmd/guild-server)`. The
Tauri build embeds the `client` output.

Set `version` to the product version for a stable release or to the intended
preview version for a develop installation. Set `image` to an immutable image
reference that identifies this build. Build the image from a clean checkout:

```bash
commit="$(git rev-parse HEAD)"
docker build -f Dockerfile.server \
  --build-arg "GUILD_BUILD_COMMIT=$commit" \
  --build-arg "GUILD_BUILD_VERSION=${version:?Set the server version}" \
  -t "${image:?Set the server image reference}" .
```

Publish the image to the installation's registry, or load it onto the eligible
nodes when the installation uses preloaded images. Set `image` to the image
reference in the installation's managed Helm values. For a first installation,
follow the [Helm setup guide](../deploy/kubernetes/README.md#apply-and-verify).
For an existing installation, set `chart`, `context`, `namespace`, and `values`
to the chart, kube context, release namespace, and maintained values file. Set
`BASE` to the deployed origin:

```bash
helm upgrade guild "$chart" --kube-context "$context" \
  --namespace "$namespace" -f "$values" --wait --timeout 10m
```

Verify the reported version at the deployed origin:

```bash
curl -fsS "$BASE/api/v1/health" \
  | jq -e --arg version "$version" --arg commit "$commit" \
    '.status == "ok" and .version == $version and .commit == $commit'
```

Health, WebSocket identity, and release eligibility use the version and source
commit baked into the Go binary. A production deployment must use the exact
source commit and stable version of a published signed desktop release. Follow
the [mandatory pairing procedure](clients.md#pairing-a-deployment-with-a-desktop-release).
For a published preview, create its pending pin before the Helm upgrade. A
preview is not valid for production.

---

## 2. The big gotcha: the frontend dist is baked into the server IMAGE

The Go server (`server/`, `Dockerfile.server`) builds both SPAs in the `webui`
stage and serves them from `/app/client/dist` (`GUILD_WEB_DIST`) and
`/app/controlcenter/dist` (`GUILD_CONTROL_DIST`) inside the image
(`server/pkg/web/`):

- **A local `vite build` (or any edit under `client/` or `controlcenter/`) does
  NOT change what the cluster serves.** The running pod serves whatever was
  baked into its image. Editing files, rebuilding locally, or restarting the
  pod does not ship frontend changes.
- If the image has no dist directory, HTML routes return 503 while `/api/v1/*`
  continues to work.

### Shipping a frontend or backend change

Use the [version-stamped server build and Helm rollout](#1-build-and-deploy-the-server)
for frontend and backend changes.

- Changing anything under `client/`, `controlcenter/`, or
  `packages/{ui,wire}` invalidates the `webui` stage.
- Changing anything under `server/` invalidates the `gobuild` stage only.
- For long builds run them detached (see §7).

### Verify the new bundle actually went live

```bash
curl -fsS "$BASE/thread/x" | grep -oE 'index-[A-Za-z0-9_-]+\.js'
```

Compare the served asset hash with the bundle in the new image.

---

## 3. Dockerfile stage map (`Dockerfile.server`)

| Stage | Base | Does |
| --- | --- | --- |
| `webui` | `node:22-alpine` | `npm ci` + `npm run build --workspace client && npm run build:control` (uses `packages/{ui,wire}`, `client/`, `controlcenter/`) |
| `gobuild` | `golang:1.27-alpine` | `go mod download` + static `CGO_ENABLED=0` Go build of `./cmd/guild-server` with embedded SQL migrations and `-X main.Version`/`-X main.Commit` ldflags |
| runtime | `gcr.io/distroless/static-debian12:nonroot` | `/app/guild-server`, `/app/assets/exec_policy_base.rules`, `/app/client/dist`, `/app/controlcenter/dist` running as `nonroot:nonroot` on port `8080` |

Notes:

- npm dependencies are hoisted via root workspaces; adding a frontend
  dependency requires updating `package-lock.json` because the lockfile is
  copied into the `webui` stage.
- Build context is the repo root, so any new asset the image needs must be
  copied explicitly in `Dockerfile.server`.

---

## 4. Cluster specifics

- The chart at `deploy/kubernetes/guild` installs Guild, its network policies,
  optional S3-compatible object storage (`guild-objects`), optional Guild
  Gateway, and an optional Substrate `WorkerPool`. The
  [Helm guide](../deploy/kubernetes/README.md) describes its values.
- Substrate runs isolated Actors for hosted Turns. Guild Gateway owns model and
  MCP routing. Memory runs through configured MCP lifecycle hooks.
- Registry bundles and attachments live in the installation's S3 bucket.

---

## 5. First-run / admin plumbing

- First sign-in through Keycloak OIDC initializes the organization using
  `GUILD_ORG_NAME`. Any Keycloak user carrying the configured
  `GUILD_OIDC_ADMIN_ROLE` (`guild-admin` by default) receives Guild `admin`
  access immediately.
- Configure hosted model providers, routes, spend limits, quotas, and
  Integrations in Guild Gateway. Control Center manages workspace settings,
  default Thread and Routine Profiles, Harnesses, lifecycle hooks, Skills, Apps,
  registry reviews, Usage, and Activity.
- Desktop pairing: generate a pairing code in the web app (Settings → Connect
  desktop app); the desktop client pairs against the public host.

---

## 6. PWA / service worker (rarely the culprit)

`client/public/sw.js`, cache name `guild-shell-v2`:

- **Network-first** for all same-origin GETs (except `/api/` — always
  passthrough): fresh response when online, cache only as offline fallback,
  successful responses refresh the cache.
- A stale UI after deploy is almost always the image's baked frontend dist (§2),
  not the service worker. A plain reload picks up a new `index.html`.

---

## 7. Running long rebuilds detached

Run the stamped build from §1 in a detached systemd transient unit with an
explicit working directory. Follow the unit's journal and check its exit status
before deploying the image.

---

## 8. Desktop clients (summary; full detail in `docs/clients.md`)

- One binary (`guild-desktop` crate): the GUI hosts the engine in-process;
  `daemon` runs the same engine headless on the local socket (manual or a
  systemd user unit); CLI verbs (`login`, `chat`, `publish`, `install`,
  `verify`) use the local socket. The dev/test `guild-app-server` binary also
  runs a JSON-RPC stdio loop when called with no arguments.
- Auto-updater: Tauri updater, minisign keypair `~/.tauri/guild.key`
  (passwordless), pubkey baked into `client/src-tauri/tauri.conf.json`. The
  endpoint is the paired server's: `check_and_prepare_update`
  (`client/src-tauri/src/lib.rs`) builds
  `<session.base_url>/api/v1/updates/latest.json` and overrides the plugin's
  configured list at runtime, so one client build follows whichever stack it
  paired with. The `endpoints` entry in `tauri.conf.json` is a placeholder the
  runtime replaces. `createUpdaterArtifacts: true`.
- `scripts/release-clients.sh` delegates preview stamping and publication to
  `scripts/release.mjs`. GitHub Releases hosts the signed artifacts.
- Set `GUILD_RELEASE_REPOSITORY=owner/repository`. The server resolves the
  exact desktop release for its embedded version and commit. The updater
  endpoint and release download API serve its verified GitHub URLs.
- Verify the deployed version and all four signed updater targets after rollout.
- Release builds need current node dependencies and an explicit full `PATH`
  when run detached. The local builder installs isolated dependencies and shares
  npm and Cargo caches.
- Local desktop dev: `npm run dev --workspace client` (vite, port 1420 strict) +
  `npm run tauri --workspace client -- dev`; `devUrl` in `tauri.conf.json`
  points at `:1420`. The GUI hosts the engine in-process (`guild-app-server` is
  a library dependency of `guild-desktop`), so `tauri dev` rebuilds it with the
  GUI.

---

## 9. Quick recipes

```bash
kubectl --context "$context" -n "$namespace" logs deploy/guild -f
```

## Daemon watch-items

Maintenance notes for the engine's local socket host (the GUI in-process,
or the `Guild daemon` / `guild-daemon.service` headless host). Check these
when touching releases, tests, or the daemon itself.

1. **Every build carries its release version.** Stable product versions are
   committed only by the master release workflow. Branch builds stamp a
   temporary `-dev.<build-number>` version in an isolated checkout. The attach
   handshake reads `CARGO_PKG_VERSION`, so previews also distinguish running
   engines.

2. **Daemon shutdown is unconditional** (`process::exit(0)` after
   `run_daemon()` in both binaries). Clients holding a socket mid-request
   get dropped connections at shutdown — deliberate: waiting for them
   deadlocks tokio runtime teardown (blocking tasks ↔ client EOF).
   Don't "fix" the exit into a graceful drain without solving that.

3. **Test-hygiene pattern for anything touching the daemon:** every test
   must use a distinct socket path (they collide on PID-derived names when
   run in parallel), clients should set a read timeout (5s) so a
   regression fails fast instead of hanging the suite, and a fake server
   on a socketpair must hold its end open until the client closes (early
   close = EPIPE/EOF races; also: writes to one end arrive at the OTHER
   end — crossed ends make the client read back its own requests).

4. **Overrides for dev:** `GUILD_DAEMON_SOCKET` (socket/pipe path).
   Release builds use `cargo xwin check` (msvc) and `cargo zigbuild --lib`
   (apple) as compile gates; full binary links happen in the release pipeline
   (Windows SDK / macOS SDK needed there).

## 10. Version sync — one product version everywhere (mandatory)

The product carries a single version (the one in `client/Cargo.toml`'s
`[workspace.package]`). It must match across all synchronized manifests; the
health endpoint, the updater manifest checks, and the release scripts compare
against it so drift reads as a mismatched client or a stale server.

The complete list of synchronized version files (`scripts/bump-version.sh`):

| File | What it versions |
| --- | --- |
| `client/Cargo.toml` (`[workspace.package] version`) | Every Rust workspace crate: `protocol`, `guild-core`, `app-server`, and `guild-desktop` (`version.workspace = true`) |
| `client/src-tauri/tauri.conf.json` | Desktop updater bundle version |
| `client/package.json` | Work SPA build; release manifests use it |
| `packages/ui/package.json` | Shared UI kit |
| `package-lock.json` | Workspace member version entries (`client`, `packages/ui`) |
| `client/Cargo.lock` | Workspace crate version entries for `protocol`, `guild-core`, `app-server`, and `guild-desktop`; refreshed by `cargo update -w` |

The Go server (`server/`) receives its version and source commit at build time
through `Dockerfile.server` build args (`GUILD_BUILD_VERSION`,
`GUILD_BUILD_COMMIT`) linked into `main.Version` and `main.Commit` and reported
by `GET /api/v1/health`.

**Stable version commits belong to the master release workflow.** It invokes
`scripts/bump-version.sh <semver>` to update all manifests and lock entries
before building. CI checks synchronization and rejects version changes on other
branches, except synchronization from master. Local and branch releases stamp a
temporary next-patch `-dev.<build-number>` version with `--build` in a
disposable checkout. See `docs/clients.md` §4 for publication and per-stack
approval.

The desktop release paired with a deployment matches the version reported by
the running server. Daily GitHub cleanup preserves the newest ten previews, all
previews under fourteen days old, and installation pins; see `docs/clients.md`
§4. Stable releases are retained.
