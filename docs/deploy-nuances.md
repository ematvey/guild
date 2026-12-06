# Guild — deploy nuances

Build, deploy, and verify Guild on Kubernetes. See [desktop client releases](clients.md)
and the [Helm install guide](../deploy/kubernetes/README.md).

## 0. Backing services

The installation supplies PostgreSQL, ClickHouse, and S3-compatible storage.
Use the installation's values and Secrets to configure service endpoints and
credentials as described in the Helm install guide.

Guild proxies browser telemetry through the server: `POST /faro/collect`
forwards to `GUILD_FARO_URL` (an empty value disables forwarding).
The switch is the workspace's: `telemetry_enabled` in `org_kv`, **on when
absent**, admin-only (`Settings → Telemetry`, `PUT /api/v1/org/telemetry`).
The value rides the `workspace_identity` frame, so every client starts or
stops collecting live.


Set `OTEL_EXPORTER_OTLP_ENDPOINT` to the installation’s OpenTelemetry
Collector base URL. Guild exports Run spans over OTLP/HTTP JSON under
the `guild.genai` instrumentation scope. kagent and agentgateway export their
own model, tool and transport observations. The Collector routes traces and
holds backend credentials. Activity reads historical call facts from ClickHouse.
`GUILD_TRACE_PAYLOADS=0` disables content capture on Guild spans. Configure
payload capture for kagent and agentgateway on their respective runtimes.
GenAI traces include the originating member's email as `user.email` by
default. Set `GUILD_OTLP_TRACE_USER_EMAIL=0` in the installation Secret to
omit it. The member UUID remains `user.id`. Internal root Runs have neither
member attribute.

Member MCP browser authorization uses the public HTTPS origin from `GUILD_API_URL`
for its callback at `/api/v1/mcp/oauth/callback`. The Helm chart derives that
origin from `publicOrigin` or the ingress host.

Tests use isolated databases and buckets on the configured test services.
Override endpoints via `GUILD_TEST_PG_URL`, `GUILD_TEST_CLICKHOUSE_URL`, and
`GUILD_TEST_S3_URL`. Supply test credentials through the environment or the
gitignored `test.env` at the repository root.

---

## Agent execution and memory

Set `GUILD_KAGENT_URL` to the private kagent controller URL.
`GUILD_KAGENT_PERSONAL_AGENT` names the default kagent Agent for personal
Threads in `namespace/name` form. `GUILD_KAGENT_AGENTS` is a JSON object
mapping Guild Agent UUIDs to kagent Agent names in the same form.
Guild checks the Member's Agent grants and pins the target when kagent
creates the Session. A different mapping applies to new Threads.

Set kagent Helm’s `config.sessions.idleTtl` to `0s` for installations
that retain live Sessions with their Guild Threads. kagent owns the durable
Session and its checkpoint storage. Guild reads and projects the Task state.

Set `GUILD_HINDSIGHT_URL` for private recall and explicit Agent memory
publication. Supply `GUILD_HINDSIGHT_API_KEY` from a Secret when the service
requires a credential. Agent managers publish and remove documents at
`/api/v1/agents/:id/memory/:documentId`. Publication accepts JSON with
a `content` field and a stable document UUID.

A Member with Agent use access can save and remove a private note at
`/api/v1/agents/:id/private-memory/:documentId`. Guild uses the authenticated
Member's bank, scoped to the Org and Agent. Sending a message alone never
retains it in Hindsight.

Set `GUILD_TITLE_MODEL_URL` and `GUILD_TITLE_MODEL` to name new Threads
through an OpenAI-compatible chat-completions endpoint and a gateway model
alias. The same endpoint and alias serve the hosted tool approval judge
in Approve for me mode. Leave both unset to derive titles from the first
nonblank message and ask the Member when a tool decision needs a judge.

## MCP gateway

For direct kagent delegation, set `GUILD_CORPORATE_MCP_AUDIENCE` with the
deployment's OIDC settings and leave `GUILD_CORPORATE_MCP_GATEWAY_KEY` unset.
Guild attaches the validated, short-lived bearer to A2A Turn admission and
approval resume. The Agent's `RemoteMCPServer` binding selects bearer
passthrough for a gateway route that validates the issuer and audience.

For corporate Actor MCP exchange, set `GUILD_CORPORATE_MCP_AUDIENCE` and
`GUILD_CORPORATE_MCP_GATEWAY_KEY` with the deployment's OIDC settings. Use a
base64url gateway key generated from at least 32 random bytes. Set
`GUILD_CORPORATE_MCP_SCOPE` when the issuer requires a scope to select the
resource audience. The issuer must support standard token exchange for the
configured Guild OAuth client and issue MCP-only bearer tokens with at most
five minutes remaining. Keep the key in the installation Secret and the
private Actor ingress configuration. The ingress authenticates to
`/api/v1/internal/org-mcp/exchange` using `X-Guild-MCP-Gateway` and forwards
the dedicated `guild-corporate-mcp` Actor bearer. It places the returned
access token and Actor proof on the request to the shared MCP route. The
shared route verifies both credentials and removes them before dispatch.

Set `GUILD_MCP_GATEWAY_URL` to an internal agentgateway origin to
route organization MCP discovery and calls, and the hosted tools for a Member's enabled connections. Give this listener
its own ingress policy admitting Guild. For each allowed MCP endpoint and OAuth
token endpoint, configure an exact POST route at `/connectors/<sha256>`. The
hash is lowercase hex over the UTF-8 canonical URL (`new URL(endpoint).href`).
The URL may contain a path. Credentials, query strings, and fragments are
excluded from this route form. Use a static backend and rewrite the authority
and path to that same endpoint. Enable backend TLS for HTTPS endpoints.

Guild selects the route after checking the active Session and the Member's
Agent access. The gateway forwards the Member's credential with the request.
A connector whose route is missing stays unavailable to the Turn. Configure the
kagent RemoteMCPServer to request the `guild-personal-mcp` and
`kagent-agent-info` Actor audiences. Use separate AgentTemplate tool bindings
for discovery and dispatch, and require approval on the `personal_mcp_call` binding.
The organization tools use the `guild-org-mcp` and `kagent-agent-info` Actor
audiences and require approval on the `org_mcp_call` binding. Give the personal
and organization RemoteMCPServers distinct origins so kagent can install
separate Actor credentials for each authority.

Independent workloads connect to a separate internal listener on the same
gateway. Configure its trusted issuer, verification keys, and dedicated token
audience. Bind access to the verified workload identity and constrain the
allowed tool catalog and operations at that listener. In Kubernetes, project
a short-lived ServiceAccount token with the listener's audience and bind
permissions to both the service account subject and UID. Refresh pinned JWKS
from the issuer before signing-key rotation. A delegated upstream identity is
assigned in gateway policy, and the caller supplies only the MCP arguments.

A shared gateway service can expose separate MCP paths for workload tokens and
Guild Actor tokens. Both paths use the connector's tool names and schemas,
filtered to the tools each path authorizes. On the Guild path, send the exact
tool name and arguments to Guild's
authorization callback before dispatch. Use the approved Member identity for
upstream delegation. On the workload path, use the configured workload binding.
Keep any internal listener that trusts the resulting identity on loopback and
strip the client credential before forwarding.

A Guild-authorized file tool stages its bounded binary response through the
active Turn's hosted upload endpoint and returns the resulting download URL.
The gateway forwards only the upstream OAuth credential to the connector.
It uses the Actor credential on the upload to Guild.

Set `GUILD_HOSTED_FILES_ORIGIN` to the internal Agent Gateway origin used by
hosted Actors. Route `/api/v1/internal/hosted-files` to Guild and admit the
Substrate egress gateway on that listener. The Actor destination policy must
inject its JWT in the `Authorization` header on ordinary HTTP requests and
include the `guild-hosted-files` and `kagent-agent-info` audiences. Guild checks
the Actor's current Thread and Turn for downloads and uploads.

When the Substrate egress image uses Agent Gateway v1.7.0, build it with the
[Actor JWT injection patch](../deploy/kubernetes/agentgateway-v1.7.0-actor-jwt.patch).
The patch injects the JWT for an explicitly configured Actor destination even
when the request has no authorization header.

## OIDC sign-in

Set `GUILD_OIDC_ISSUER`, `GUILD_OIDC_CLIENT_ID` and
`GUILD_OIDC_CLIENT_SECRET` on the server. Supply the client secret from the
installation's Secret. Register `/api/v1/auth/oidc/callback` at the public
origin configured by `GUILD_API_URL`. Leaving all three settings empty
disables OIDC. A partial configuration fails startup.

## Experimental deployment origin

Set `publicOrigin` in the experiment chart to the HTTPS origin served by
the deployment's reverse proxy. The proxy forwards HTTP and WebSocket
traffic to the Guild Service. OIDC callbacks and browser sign-in use the
same origin. Register its callback with the identity provider.

The experiment uses its own PostgreSQL database, object storage, ClickHouse,
kagent, and Hindsight. When importing a Develop installation, copy Guild
records and the referenced object data into those stores. Bring across the
source encryption key for imported encrypted Guild records, configure a new
session signing key, and point connectors and service URLs at the intended
experimental targets.

## Remote images

Set `GUILD_REMOTE_IMAGES` to `auto`, `click`, or `never` on the server.
The default is `auto`. The selected policy applies to every Org in the
deployment. Set it explicitly when importing an Org that requires click
to load or blocks remote images.

## 1. Build and deploy the server

The image builds and embeds the Work frontend and the Control Center independently. The server serves Work at `/` and Control Center at `/control`. For local builds, run `npm run build --workspace apps/desktop` and `npm run build:control`. The Tauri build embeds the Work output.

Set `version` to the product version for a stable release or to the intended
preview version for a develop installation. Set `image` to an immutable image
reference that identifies this build. Build the image from a clean checkout.

```bash
commit="$(git rev-parse HEAD)"
docker build -f Dockerfile.server-ts \
  --build-arg "GUILD_BUILD_COMMIT=$commit" \
  --build-arg "GUILD_BUILD_VERSION=${version:?Set the server version}" \
  -t "${image:?Set the server image reference}" .
```

Publish the image to the installation's registry, or load it onto the eligible
nodes when the installation uses preloaded images. Set `image` to the
image reference in the installation's managed Helm values. For a first
installation, follow the [Helm setup guide](../deploy/kubernetes/README.md#apply-and-verify).
For an existing installation, set `chart`, `context`, `namespace`, and
`values` to the chart, kube context, release namespace, and maintained values
file. Set `BASE` to the deployed origin.

```bash
helm upgrade guild "$chart" --kube-context "$context" \
  --namespace "$namespace" -f "$values" --wait --timeout 10m
```

Verify the reported version at the deployed origin.

```bash
curl -fsS "$BASE/api/v1/health" \
  | jq -e --arg version "$version" --arg commit "$commit" \
    '.status == "ok" and .version == $version and .commit == $commit'
```

Health, WebSocket identity, and release eligibility use the version baked into
the image. When deploying a paired desktop release, use the
[release pairing procedure](clients.md#pairing-a-deployment-with-a-desktop-release).
For a published preview, create its pending pin before the Helm upgrade.

---

## 2. The big gotcha: the frontend dist is baked into the server IMAGE

The TS server (`apps/server`, `Dockerfile.server-ts`) builds the chat SPA
in a `webui` stage and serves it from disk at `apps/desktop/dist` inside
the image (`GUILD_WEB_DIST` default; `apps/server/src/http/web.ts`):

- **A local `vite build` (or any edit under `apps/desktop/`) does NOT change
  what the cluster serves.** The running pod serves whatever was baked into
  its image. Editing files, rebuilding the frontend locally, even restarting
  the pod — none of it ships frontend changes.
- If the image has no dist, pages answer with the 503 hint ("chat app not
  built") and the API still works.

### Shipping a frontend change

Use the [version-stamped server build and Helm rollout](#1-build-and-deploy-the-server)
for frontend and backend changes.

- The image's `webui` stage runs `npm ci --workspace apps/desktop` + `vite
  build` (it also needs `packages/ui/src` and `packages/wire/src`). Changing
  anything under `apps/desktop/` or
  `packages/ui/` invalidates that stage; the TS compile stage is
  independent, so npm is usually the long pole.
- Backend changes (`apps/server/src`) invalidate the build stage only —
  same recipe.
- For long builds run it detached (see §7).

### Verify the new bundle actually went live

```bash
curl -fsS "$BASE/thread/x" | grep -oE 'index-[A-Za-z0-9_-]+\.js'
```

Compare the served asset hash with the bundle in the new image.

---

## 3. Dockerfile stage map (`Dockerfile.server-ts` — the live image)

| Stage | Base | Does |
|---|---|---|
| `build` | node:22 | `npm ci --workspace apps/server` (dependencies, assets, migrations; no compile) |
| `webui` | node:22 | `npm ci --workspace apps/desktop` + `vite build` (chat SPA, needs `packages/ui/src` + `packages/wire/src`) |
| runtime | node:22-slim + Bun | production `node_modules` + the server sources + the SPA dist + the static exec-policy rules + migrations; `bun src/index.ts` |

Notes:

- npm deps are hoisted via root workspaces; each stage copies
  `package.json`/`package-lock.json` + its apps only — **adding a
  dependency requires the lockfile update to flow through** (lockfile is
  COPYed in every stage).
- Build context is the repo root, so anything new the
  build needs must be COPYed explicitly.

---

## 4. Cluster specifics

- The chart at `deploy/kubernetes/kagent-poc` installs Guild and its network policies and can provision ClickHouse and object storage. The [Helm guide](../deploy/kubernetes/README.md) describes its dependencies.
- kagent runs hosted Tasks and Sessions on Substrate. Hindsight stores scoped memory.
- Registry bundles and attachments live in the installation's S3 bucket.

---

## 5. First-run / admin plumbing

- Bootstrap (once, until an admin exists):
  `POST /api/v1/auth/bootstrap` with `{"email","password"}`.
- Configure hosted model routes in agentgateway and Agent instructions in the
  kagent AgentTemplate. Control Center manages Guild access, Agents, Skills,
  Apps, registry approvals, and Activity.
- Desktop pairing: generate a code in the web app (Settings → Connect
  desktop app); the desktop client pairs against the public host.

---

## 6. PWA / service worker (rarely the culprit)

`apps/desktop/public/sw.js`, cache name `guild-shell-v2`:

- **Network-first** for all same-origin GETs (except `/api/` — always
  passthrough): fresh response when online, cache only as offline fallback,
  successful responses refresh the cache.
- So a stale UI after deploy is almost never the SW — it's the
  embed-at-build-time binary (§2). A plain reload picks up new index.html
  fine.
- Known console noise: `/favicon.ico` and `/icon-192.png` return 503 from
  the server on some loads — cosmetic bug in the server's static/asset
  handling, not a deploy problem.

---

## 7. Running long rebuilds detached

Run the stamped build from §1 in a detached systemd transient unit with an
explicit working directory. Follow the unit's journal and check its exit status
before deploying the image.

---

## 8. Desktop clients (summary; full detail in `docs/clients.md`)

- One binary (`guild-desktop` crate), three modes: GUI / `engine` (self-
  spawned JSON-RPC over stdio) / headless CLI verbs (`login`, `chat`,
  `publish`, `install`, `verify`).
- Auto-updater: Tauri updater, minisign keypair `~/.tauri/guild.key`
  (passwordless), pubkey baked into `apps/desktop/src-tauri/tauri.conf.json`.
  The endpoint is the paired server's: `check_and_prepare_update`
  (`apps/desktop/src-tauri/src/lib.rs`) builds
  `<session.base_url>/api/v1/updates/latest.json` and overrides the plugin's
  configured list at runtime, so one client build follows whichever stack it
  paired with. The `endpoints` entry in `tauri.conf.json` is a placeholder
  the runtime replaces. `createUpdaterArtifacts: true`.
- `scripts/release-clients.sh` delegates preview stamping and publication
  to `scripts/release.mjs`. GitHub Releases hosts the signed artifacts.
- Set `GUILD_RELEASE_REPOSITORY=owner/repository`. The server resolves the
  exact desktop release for its embedded version and commit. The updater
  endpoint and release download API serve its verified GitHub URLs.
- Verify the deployed version and all four signed updater targets after rollout.
- Release builds need current node dependencies and an explicit full `PATH`
  when run detached. The local builder installs isolated dependencies and shares npm and Cargo caches.
- Local desktop dev: `npm run dev` (vite, port 1420 strict) +
  `npm run tauri dev`; `devUrl` in `tauri.conf.json` points at :1420. The
  GUI hosts the engine in-process (`guild-app-server` is a library
  dependency of `guild-desktop`), so `tauri dev` rebuilds it with the GUI.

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
   committed only by the master release workflow. Branch builds stamp a temporary
   `-dev.<build-number>` version in an isolated checkout. The attach handshake
   reads `CARGO_PKG_VERSION`, so previews also distinguish running engines.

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
   Release builds use `cargo xwin check` (msvc) and `cargo zigbuild --lib` (apple) as
   compile gates; full binary links happen in the release pipeline
   (Windows SDK / macOS SDK needed there).

## 10. Version sync — one product version everywhere (mandatory)

The product carries a single version (the one in `Cargo.toml`'s
`[workspace.package]`). It must be the
same in every place it lives; the health endpoint, the updater manifest
checks and the release scripts all compare against it, so drift reads as a
mismatched client or a stale server.

The complete list of places:

| File | What it versions |
|---|---|
| `Cargo.toml` (`[workspace.package] version`) | every workspace crate: `protocol`, `guild-core`, `app-server`, and the desktop (`version.workspace = true`) |
| `apps/desktop/src-tauri/tauri.conf.json` | desktop updater bundle version |
| `apps/desktop/package.json` | desktop SPA build; the release manifests use it |
| `apps/server/package.json` | TS server; `GUILD_TS_SERVER_VERSION` reads it → `/api/v1/health` |
| `packages/ui/package.json` | shared UI kit |

**Stable version commits belong to the master release workflow.** It invokes
`scripts/bump-version.sh <semver>` to update all manifests and lock entries before
building. CI checks synchronization and rejects version changes on other branches,
except synchronization from master. Local and branch releases stamp a temporary
next-patch `-dev.<build-number>` version with `--build` in a disposable checkout.
See `docs/clients.md` §4 for publication and per-stack approval.

The desktop release paired with a deployment matches the version reported by
the running server. Daily GitHub cleanup preserves the newest
ten previews, all previews under fourteen days old, and installation pins; see
`docs/clients.md` §4. Stable releases are retained.

### Guild-managed Assistant on an existing platform

Enable `managedAgent` in the experiment chart. Select an existing kagent
Harness and ModelConfig, and allow the Guild service account to reach the
Kubernetes API. Set `managedAgent.organizationMcpUrl` to the existing company MCP endpoint.
The chart creates the kagent registration and forwards delegated caller
tokens. Use `managedAgent.organizationMcpServer` to bind an existing
registration with platform-managed settings.

Set `managedAgent.gateway.name`, namespace, listener and port to attach
the release's machine and hosted-file routes to an existing Agent Gateway.
The chart owns the two internal routes, their DNS aliases, the machine MCP
registration and the hosted-file Actor egress policy. Guild still checks
Actor identity and Thread authority on each call. Publish only company
routes on external MCP ingress.
