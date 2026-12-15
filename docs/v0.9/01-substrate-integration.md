# Guild v0.9 — Agent Substrate Integration (`substrate@v1.0.0`)

This specification defines how `guild-server` (`server/pkg/substrate`) and `guild-gateway` integrate directly with **Agent Substrate (`github.com/kagent-dev/substrate@v1.0.0`)** deployed in namespace `ate-system`. Every API name, port, SPIFFE identity, volume type, and ordering constraint below reflects verified `v1.0.0` Substrate contracts.

---

## 1. Control API Client & SPIFFE mTLS Authentication

### Go Module & Unified Control Service

| Setting | Value |
| --- | --- |
| Go module | `github.com/kagent-dev/substrate@v1.0.0` |
| Go import | `ateapipb "go.ate.dev/substrate/api/ateapi/v1"` |
| gRPC service | `substrate.ateapi.v1.Control` |
| Target URI | `dns:///api.ate-system.svc:443` |
| Service config | `{"loadBalancingConfig":[{"round_robin":{}}]}` (headless Service DNS resolution) |
| Server CA trust | `ClusterTrustBundle` `servicedns.podcert.ate.dev/identity` (`podcert.ate.dev/canarying: live`) |

`api.ate-system.svc` is a Kubernetes headless Service fronting `ate-api-server` replicas. Using the `dns:///` resolver with `round_robin` ensures balanced distribution across replicas and automatic endpoint re-resolution on rollout.

### Client SPIFFE mTLS (`podCertificate` Projected Volume)

`guild-server` authenticates to both `ate-api-server` and `atenet-router` with a short-lived X.509 SPIFFE SVID provided by a Kubernetes `podCertificate` projected volume:

- **Signer**: `podidentity.podcert.ate.dev/identity`
- **Key type**: `ECDSAP256`
- **Projected file**: `/var/run/secrets/ate/identity/credential-bundle.pem` (`credentialBundlePath: credential-bundle.pem`), containing the leaf certificate, intermediate chain, and ECDSA private key in PEM format.
- **Dynamic per-handshake reload**: `pkg/substrate` configures `tls.Config.GetClientCertificate` (and refreshes `RootCAs` from `/var/run/secrets/ate/ca/ca.crt` via `VerifyPeerCertificate` or an mtime-cached loader) so kubelet-driven certificate rotations take effect immediately on new TLS handshakes without restarting `guild-server`.

```go
tlsCfg := &tls.Config{
    MinVersion: tls.VersionTLS13,
    ServerName: serverName, // "api.ate-system.svc" or "atenet-router.ate-system.svc"
    RootCAs:    caBundle.Pool(),
    GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
        return svidLoader.CurrentCertificate()
    },
}
```

### Substrate Control-Plane Authorization

The SPIFFE principal ID of the `guild-server` ServiceAccount (`spiffe://cluster.local/ns/guild/sa/<sa>`, e.g., `spiffe://cluster.local/ns/guild/sa/guild`) **MUST** be configured in the Substrate installation Helm values in both locations:

```yaml
ateApi:
  authorization:
    bootstrapOwners:
      - "spiffe://cluster.local/ns/guild/sa/guild"

atenetRouter:
  ingressAllowedSPIFFEIDs:
    - "spiffe://cluster.local/ns/guild/sa/guild"
```

> **Note**: `guild-gateway` does **not** call `ate-api-server` or `atenet-router` and does **not** mount a `podCertificate` SVID. It only mounts the `ClusterTrustBundle` CA to verify `https://idp.ate-system.svc/openid/v1/jwks`.

---

## 2. Resource Lifecycle & Hard Substrate Constraints

### 2.1 Atespace (`guild`)

- On startup, `guild-server` ensures the deployment's atespace (default `"guild"`, configurable per isolated Guild installation) exists via `GetAtespace` / `CreateAtespace`.
- **Hard Constraint**: **Never reuse a deleted atespace name.** Substrate retains internal state tied to atespace names; tearing down an installation requires a fresh atespace name if the previous one was deleted.

### 2.2 Content-Addressed Immutable `ActorTemplate` (`<harness>-<sha12>`)

`ActorTemplate` objects are immutable once created. `pkg/substrate` computes a canonical SHA-256 digest over the rendered template specification (digest-pinned image, CPU/memory, sorted env map, volumes, wakeup probe, snapshot config) and names the template `<harness>-<sha12>` (for example, `codex-7f3a9c12e4b0`).

| Field / Constraint | v0.9 Contract |
| --- | --- |
| **Container image** | **Digest-pinned `@sha256:...` REQUIRED** (e.g., `registry.example.com/guild/harness-codex@sha256:...`). Mutable tags (`:latest`, `:v0.9`) are rejected at validation time and by Substrate. |
| **Compute resources** | Explicit `cpu_millicores` and `memory_bytes` are **REQUIRED** (e.g., `2000` millicores, `2147483648` bytes default; overridable per Profile within org bounds). |
| **Environment variables** | Maximum **32** env vars, **literal values only**, each value **≤ 32,768 characters**. Never pass secrets or API keys here — only non-secret wiring (`GUILD_GATEWAY_URL`, `GUILD_CONTROL_URL`, `GUILD_HARNESS_PORT=80`, `GUILD_PROBE_PORT=8081`, `SSL_CERT_FILE` when HTTPS MITM is enabled). |
| **Durable volume** | `durable_dir` mounted at `/data` with mode **`0777`**. Persists Thread files, local git checkouts, and harness working state across suspend/resume cycles. |
| **System info volume** | `system_info` volume providing `actor_metadata` (actor name, atespace, UID metadata) plus `trust_bundle` whenever Profile-configured HTTPS MITM egress (`HttpsRule`) is enabled so the Harness trusts the `egress-mitm.ate.dev` CA. |
| **Wakeup probe** | HTTP `GET /readyz` on dedicated port **`8081`** (recommended default so port `80` serves pure HTTP/2 h2c gRPC without protocol multiplexing; port `80` is also supported if a Harness multiplexes `/readyz`). `ResumeActor` blocks until `wakeup_probe` returns HTTP `200`. |
| **Preview header** | Outgoing gRPC metadata **`ate-preview-allowed: true`** **MUST** be attached whenever `snapshot_config.storage_location` or `golden_egress_policy` is set on template RPCs. |

#### Snapshot Fidelity Choice (`VOLUMES` vs `MEMORY`)

Substrate supports two `snapshot_config.preferred_fidelity` modes:

| Fidelity | Resume Latency | Characteristics |
| --- | --- | --- |
| **`VOLUMES`** *(v0.9 default)* | ~1–3s cold boot | Snapshots only `/data` (`durable_dir`). Cleanly re-starts the Harness process on resume. **Portable across Harness image, gVisor, and kernel upgrades** and eliminates stale TCP/HTTP2 socket state after hours or days of hibernation. |
| **`MEMORY`** *(opt-in)* | <500ms warm resume | Checkpoints full gVisor process RAM alongside `/data`. Ideal for latency-sensitive interactive coding Pools with short idle cycles, provided the Harness gracefully handles post-thaw stream reconnects and template upgrades fall back to transcript restore. |

**v0.9 Decision**: Guild defaults `ActorTemplate.snapshot_config.preferred_fidelity` to **`VOLUMES`** so Threads survive multi-day hibernation and routine Harness/cluster upgrades without snapshot invalidation. Profiles targeting interactive high-frequency workloads may opt into **`MEMORY`** fidelity; because the template name is content-addressed (`<harness>-<sha12>`), changing fidelity cleanly produces a new immutable template without disturbing running Actors.

---

### 2.3 Actor Naming & Mandatory Four-Step Provisioning Order

#### Unique UUID Actor Naming (Substrate `#2208`)

- Primary Thread Actors: `thread-<uuidv4>` (e.g., `thread-9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d`)
- Native Subagent Actors: `sub-<uuidv4>` (e.g., `sub-1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed`)
- **Hard Constraint**: **NEVER reuse an Actor name**, even after `DeleteActor` succeeds. Reusing a name within an atespace can hit Substrate issue `#2208` (`atenet-egress` `ActorJWT` cache collision returning credentials associated with the previous Actor instance).

#### Mandatory Provisioning Order

Because `CreateActor` starts an Actor in `ACTOR_STATE_SUSPENDED` and **Actors do not automatically inherit `golden_egress_policy`**, `guild-server` **MUST** execute provisioning in this exact four-step sequence before any code executes inside the sandbox:

```mermaid
sequenceDiagram
    participant GS as Guild Server (pkg/substrate)
    participant PG as PostgreSQL (actor_bindings)
    participant API as ate-api-server (Control)
    participant Pool as WorkerPool (gVisor)

    GS->>API: 1. CreateActor(atespace="guild", name="thread-uuid", template, pool)
    API-->>GS: Actor (state=SUSPENDED, actor_uid="...")

    GS->>PG: 2. INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, oidc_roles, chat_id, subagent_run_id, profile_id, tool_allowlist, tool_denylist, egress_policy_hash)
    PG-->>GS: Committed (active, revoked_at=NULL)

    GS->>API: 3. CreateActorEgressPolicy(atespace="guild", actor="thread-uuid", name="default", rules=[gateway, control, ...profile])
    API-->>GS: Policy active

    GS->>API: 4. ResumeActor(atespace="guild", name="thread-uuid")
    API->>Pool: Schedule gVisor sandbox + mount /data + run wakeup_probe GET :8081/readyz
    Pool-->>API: HTTP 200 OK
    API-->>GS: Actor (state=RUNNING)
```

1. **`CreateActor`**: Allocates the Actor in `ACTOR_STATE_SUSPENDED` and returns its immutable `actor_uid`.
2. **Persist `actor_bindings`**: Inserts the row keyed by `actor_uid` with `atespace`, `actor_name`, `org_id`, `user_id` (nullable for bots and workloads), `principal_kind` (`"human"` | `"bot"` | `"workload"`), `email`, `role`, `oidc_roles` (`TEXT[]`), `chat_id`, `subagent_run_id` (nullable), `profile_id`, `tool_allowlist`, `tool_denylist`, `egress_policy_hash`, `created_at`, `last_seen_at`, and `revoked_at = NULL`. Committing this row **before** `ResumeActor` eliminates any race where a booting Harness makes an egress call before `guild-gateway` or `guild-server` recognizes `actor_uid`.
3. **`CreateActorEgressPolicy` (`name: "default"`)**: Attaches the default-deny policy with exact `guild-gateway` and `guild-control` `ActorJWT` injection rules (plus any Profile-scoped external HTTPS/TLS rules) **before** `ResumeActor`.
4. **`ResumeActor`**: Schedules the sandbox onto `WorkerPool/guild-default` and blocks until `wakeup_probe` returns HTTP `200`.

If step 2 or 3 fails, `guild-server` marks any inserted `actor_bindings` row revoked and calls `DeleteActor` so no half-configured Actor is ever resumed.

---

### 2.4 Crash Recovery (`ACTOR_STATE_CRASHED`)

When `GetActor` reports `ACTOR_STATE_CRASHED` (or an active `HarnessService` RPC fails due to sandbox termination):

1. **Snapshot Revert (Primary Path)**:
   - Call `RevertActor(atespace="guild", name=actorName)` to roll the Actor back to its last durable snapshot (`ACTOR_STATE_CRASHED` → `ACTOR_STATE_SUSPENDED`).
   - Verify `ActorEgressPolicy` `"default"` is intact, then call `ResumeActor`.
   - Re-open the `HarnessService` bidirectional stream passing the last committed `last_acked_seq` cursor.
2. **Fresh Replacement (Fallback Path)**:
   - Triggered if `RevertActor` fails, the Profile switched to a newer `ActorTemplate`, or the Actor crashes repeatedly within a short window.
   - Set `actor_bindings.revoked_at = now()`, call `DeleteActor` on the crashed Actor, provision a brand-new UUID Actor (`thread-<new-uuid>`) via the 4-step sequence above, seed the Thread transcript into the fresh Harness session, and persist/push a Thread notice: `"Session was restored from transcript"`.

---

### 2.5 Idle Hibernation & Teardown

| Event | Substrate RPC & Mode | `actor_bindings` & Stream Action |
| --- | --- | --- |
| **Idle timeout** (e.g., 10–15 min with no active Run) | `SuspendActor` with **`DURABILITY_MODE_ASYNCHRONOUS`** (fast non-blocking idle hibernation) | Close idle `HarnessService` stream; keep `actor_bindings` active (`revoked_at IS NULL`) for seamless next-turn resume. |
| **Explicit snapshot / checkpoint / tag / pre-upgrade drain** | `SuspendActor` with **`DURABILITY_MODE_SYNCHRONOUS`** (waits until snapshot is durably flushed to storage) | Wait for RPC completion before marking checkpoint complete. |
| **Thread delete / Native Subagent completion / Actor TTL expiry** | `DeleteActor` (treat `NotFound` as success) | **First** set `actor_bindings.revoked_at = now()` and emit `NOTIFY actor_binding_revoked` (so `guild-gateway` & `guild-server` evict cached bindings immediately), close stream, then delete Actor. |

---

## 3. `atenet-router` gRPC Ingress (Control Plane)

`guild-server` communicates with every running Harness over `atenet-router` without sidecars, NodePorts, or HTTP `CONNECT` tunnels:

- **Single Shared Connection**: `pkg/substrate` maintains **one shared `*grpc.ClientConn`** dialed to `atenet-router.ate-system.svc:443` with SPIFFE mTLS (`tls.Config.ServerName = "atenet-router.ate-system.svc"`, `RootCAs` from `servicedns.podcert.ate.dev/identity`, `GetClientCertificate` from the `podCertificate` bundle).
- **Per-RPC Actor Routing**: Every unary or streaming RPC attaches a single outgoing gRPC metadata header:
  ```text
  ate-target-actor: guild/<actorName>
  ```
  (for example, `ate-target-actor: guild/thread-9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d`).
- **Harness h2c Port `80`**: Inside the sandbox, the Harness serves HTTP/2 cleartext (**h2c**) gRPC on **port `80`**. Substrate's built-in `substrate-actors-grpc` route matches `POST` requests with `content-type: application/grpc*` and `http.version: HTTP/2.0`, forwarding HTTP/2 streams directly to container port `80` with **zero HTTP `CONNECT` tunnel**.

### Keepalive & Long-Lived Stream Resilience

Because long agent turns (multi-step reasoning, human approval waits, or slow upstream tools) can keep a `HarnessService` bidirectional stream open for tens of minutes, `guild-server` and Harnesses enforce two complementary mechanisms:

1. **HTTP/2 Keepalive Pings**:
   - Client (`guild-server` shared `atenet-router` `ClientConn`): `keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 10 * time.Second, PermitWithoutStream: true}`.
   - Server (Harness h2c gRPC server): `keepalive.EnforcementPolicy{MinTime: 15 * time.Second, PermitWithoutStream: true}` and `keepalive.ServerParameters{Time: 60 * time.Second, Timeout: 20 * time.Second}`.
2. **Cursor-Based Transparent Reconnect**:
   - If `atenet-router` idle/route timeouts, proxy reloads, or transient network resets close an active HTTP/2 stream, `pkg/runtime` does **not** fail the Run. It immediately re-dials `HarnessService/Session` on the shared `ClientConn` with `ate-target-actor: guild/<actorName>` and sends `ResumeStream{last_acked_seq}`, replaying any buffered events from the Harness without duplicating tool calls or dropping output tokens.

---

## 4. `atenet-egress` Default-Deny & `ActorJWT` Injection

Every Actor boots under **default-deny egress** enforced by `atenet-egress`. An Actor cannot reach the public internet, Kubernetes API, cloud metadata endpoints, PostgreSQL, S3, or other Actors unless an explicit rule exists in its `ActorEgressPolicy` (`name: "default"`).

### Placeholder Header Contract

1. Inside the sandbox, the Harness (and any SDK such as OpenAI/Anthropic/MCP clients) configures a static placeholder header on outbound requests to `guild-gateway` and `guild-server`:
   ```http
   Authorization: placeholder
   ```
2. `atenet-egress` intercepts the outbound HTTP request outside the sandbox, strips the placeholder value, obtains a short-lived **ES256 `ActorJWT`** from `ate-idp-server` scoped to the rule's exact `aud` and `expirationSeconds: 300`, and rewrites the header to:
   ```http
   Authorization: Bearer <ES256 ActorJWT>
   ```
3. Neither the Harness nor any tool subprocess inside `/data` ever holds a real token, signing key, or upstream API credential.

### Standard `ActorEgressPolicy` (`name: "default"`) Rules

Every Guild Actor receives two baseline `HttpRule` entries, plus optional Profile-configured external rules:

```yaml
# Logical representation of ateapipb.ActorEgressPolicy ("default")
# attached via CreateActorEgressPolicy before ResumeActor.
name: default
rules:
  # 1. Data Plane: Hosted LLM (/v1/*) and Integrations MCP (/mcp, /mcp/{slug})
  - httpRule:
      host: "guild-gateway.guild.svc.cluster.local"
      port: 8081
      allowedMethods: ["GET", "POST", "DELETE"]
      allowedPaths:
        - "/v1/*"
        - "/mcp"
        - "/mcp/*"
      actorJwtInjection:
        headerName: "Authorization"
        headerPrefix: "Bearer "
        placeholderValue: "placeholder"
        audiences: ["guild-gateway"]
        expirationSeconds: 300

  # 2. Internal Guild Callbacks: Hosted Files, Paired-Machine Tools, Guild Tools
  - httpRule:
      host: "guild.guild.svc.cluster.local"
      port: 8080
      allowedMethods: ["GET", "POST"]
      allowedPaths:
        - "/api/v1/internal/hosted-files"
        - "/api/v1/internal/hosted-files/*"
        - "/api/v1/internal/machine-tools"
        - "/api/v1/internal/guild-tools"
      actorJwtInjection:
        headerName: "Authorization"
        headerPrefix: "Bearer "
        placeholderValue: "placeholder"
        audiences: ["guild-control"]
        expirationSeconds: 300

  # 3. Optional Profile-Configured External Rules (omitted by default)
  # Option A: L7 HTTPS inspection via egress-mitm.ate.dev CA
  # (Requires system_info trust_bundle volume on the ActorTemplate)
  - httpsRule:
      host: "registry.npmjs.org"
      port: 443
      allowedMethods: ["GET", "HEAD"]

  # Option B: L4 SNI-allowlisted TLS passthrough (no MITM, no JWT injection)
  - tlsPassthroughRule:
      host: "github.com"
      port: 443
```

> **Path & Host Hygiene**: When a Profile disables paired-machine tools or hosted files, `pkg/substrate` omits the corresponding paths from the `guild-control` `HttpRule` for defense-in-depth alongside server-side authorization checks.

---

## 5. `ate-idp-server` JWKS Verification (`guild-gateway` & `guild-server`)

Both `guild-gateway` and `guild-server` embed a shared ES256 `ActorJWT` verifier (`server/pkg/substrate/actorjwt.go`), wired into `server/pkg/gateway` and `server/pkg/httpapi`.

### Verifier Configuration

| Parameter | Value |
| --- | --- |
| JWKS URL | `https://idp.ate-system.svc/openid/v1/jwks` (`GUILD_ACTOR_JWT_JWKS_URL`; legacy fallback `GUILD_SUBSTRATE_IDP_JWKS_URL`) |
| TLS Root CA | `ClusterTrustBundle` `servicedns.podcert.ate.dev/identity` (`/var/run/secrets/ate/ca/ca.crt`) |
| Expected Issuer (`iss`) | `https://idp.ate-system.svc` (`GUILD_ACTOR_JWT_ISSUER`; legacy fallback `GUILD_SUBSTRATE_IDP_ISSUER`) |
| Allowed Algorithm (`alg`) | **`ES256` ONLY** (ECDSA P-256) |
| Key Caching | In-memory map keyed by `kid`, refreshed on cache miss (rate-limited to prevent JWKS DoS) and periodic TTL (5 min) |

`server/pkg/config/config.go` reads `GUILD_ACTOR_JWT_ISSUER` and `GUILD_ACTOR_JWT_JWKS_URL`. It also accepts the legacy `GUILD_SUBSTRATE_IDP_ISSUER` and `GUILD_SUBSTRATE_IDP_JWKS_URL` fallbacks. It does not read `ATE_IDP_JWKS_URL`. `guild-gateway` reads `GUILD_ACTOR_JWT_ISSUER`, `GUILD_ACTOR_JWT_JWKS_URL`, `GUILD_ACTOR_JWT_CA_FILE`, and `GUILD_ACTOR_JWT_AUDIENCE` with the same legacy fallbacks for issuer and JWKS URL.

### Mandatory Fail-Closed Validation Checklist

Every request carrying an `ActorJWT` **MUST** pass all seven checks in order; any failure returns HTTP `401 Unauthorized` (or `403 Forbidden` for valid identity lacking resource authority):

1. **Header Algorithm**: `hdr.alg == "ES256"`. Reject `none`, `HS256`, `RS256`, or unknown algorithms on this verifier.
2. **Cryptographic Signature**: Verify ECDSA P-256 signature against the matching `kid` from `https://idp.ate-system.svc/openid/v1/jwks`.
3. **Issuer**: Exact match `claims["iss"] == "https://idp.ate-system.svc"`.
4. **Timestamps**:
   - `exp` MUST be present and `now < exp`.
   - `nbf` (if present) MUST satisfy `nbf <= now + 30s` (bounded clock skew).
5. **Exact Audience (`aud`)**:
   - **`guild-gateway`** MUST require `"guild-gateway"` in `aud` (rejects `"guild-control"`).
   - **`guild-server`** MUST require `"guild-control"` in `aud` (rejects `"guild-gateway"`).
6. **Subject (`sub`) Prefix**:
   - `sub` MUST begin with **`"actor/"`** (e.g., `actor/guild/thread-9b1deb4d-...`).
   - **Explicitly REJECT `"worker-for-actor/"`** (and any other prefix). Worker infrastructure pods must never authenticate as an Actor.
7. **`actor_uid` Extraction & Active Binding Lookup**:
   - Extract the immutable UID from the structured claim **`actor.ate.dev.actorUID`** (`claims["actor.ate.dev"]["actorUID"]`).
   - Query PostgreSQL `actor_bindings` for `actor_uid` (backed by a short-TTL in-RAM cache, e.g., 10s, immediately invalidated via PostgreSQL `NOTIFY actor_binding_revoked` on teardown or crash replacement).
   - Reject if no row exists OR `revoked_at IS NOT NULL`.
   - Construct `CallerIdentity`:
     - If `principal_kind == "human"`: `IsBot: false`, `OrgID`, `UserID`, `Email`, `Role`, plus the Member's current synced Teams and IdP roles.
     - If `principal_kind == "bot"` or `"workload"`: `IsBot: true`, `Role: "bot"`, `OrgID`, and the bound `oidc_roles` (never personal connections; enforces `allow_autonomous == true` AND role match when `audience_mode == "roles"`).
   - On `guild-server` internal callbacks, also verify `chat_id` (and `subagent_run_id`) matches the active Run and Thread resource being accessed.

### `actor_bindings` PostgreSQL Schema

The table comes from `server/migrations/0164_v09_substrate_runtime.sql`. Migrations `0168` and `0169` add `tool_denylist` and `egress_policy_hash`.

```sql
CREATE TABLE actor_bindings (
    actor_uid          TEXT PRIMARY KEY,
    atespace           TEXT NOT NULL,
    actor_name         TEXT NOT NULL,
    org_id             UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    user_id            UUID REFERENCES users(id) ON DELETE SET NULL,
    principal_kind     TEXT NOT NULL CHECK (principal_kind IN ('human', 'bot', 'workload')),
    email              TEXT NOT NULL DEFAULT '',
    role               TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('admin', 'member', 'bot')),
    oidc_roles         TEXT[] NOT NULL DEFAULT '{}',
    chat_id            UUID REFERENCES chats(id) ON DELETE CASCADE,
    subagent_run_id    UUID REFERENCES subagent_runs(id) ON DELETE CASCADE,
    profile_id         UUID REFERENCES profiles(id) ON DELETE SET NULL,
    tool_allowlist     TEXT[],
    tool_denylist      TEXT[] NOT NULL DEFAULT '{}',
    egress_policy_hash TEXT NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at         TIMESTAMPTZ
);

CREATE INDEX actor_bindings_chat_idx
    ON actor_bindings (chat_id) WHERE chat_id IS NOT NULL;
CREATE INDEX actor_bindings_subagent_run_idx
    ON actor_bindings (subagent_run_id) WHERE subagent_run_id IS NOT NULL;
CREATE INDEX actor_bindings_org_actor_name_idx
    ON actor_bindings (org_id, actor_name);
CREATE INDEX actor_bindings_active_idx
    ON actor_bindings (actor_uid) WHERE revoked_at IS NULL;
```

---

## 6. Kubernetes Deployment & NetworkPolicy Requirements

### 6.1 Namespace Label (`ate.dev/api-access=true`)

The `guild` namespace **MUST** carry label `ate.dev/api-access: "true"` so Substrate's `ate-system` network policies permit control-plane ingress from `guild` pods:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: guild
  labels:
    ate.dev/api-access: "true"
```

### 6.2 `WorkerPool/guild-default` & Zero-RBAC `ServiceAccount/guild-default`

Actors execute in gVisor sandboxes owned by a dedicated `WorkerPool` in namespace `guild`, bound to a zero-RBAC `ServiceAccount` with no API token mounted:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: guild-default
  namespace: guild
automountServiceAccountToken: false
---
apiVersion: substrate.ate.dev/v1alpha1
kind: WorkerPool
metadata:
  name: guild-default
  namespace: guild
  labels:
    guild.dev/worker-pool-name: guild-default
    guild.dev/worker-pool-namespace: guild
spec:
  serviceAccountName: guild-default
  runtimeClassName: gvisor
  # Replicas, warm pool sizing, and node selectors configured per deployment values
```

### 6.3 Projected Volumes on `deploy/guild` and `deploy/guild-gateway`

#### `deploy/guild` (Control Plane + `ate-idp-server` JWKS)

Mount both the `ClusterTrustBundle` CA and the `podCertificate` SPIFFE SVID:

```yaml
spec:
  template:
    spec:
      serviceAccountName: guild
      automountServiceAccountToken: false
      containers:
        - name: guild
          env:
            - name: GUILD_SUBSTRATE_API_ADDR
              value: "dns:///api.ate-system.svc:443"
            - name: GUILD_SUBSTRATE_ROUTER_ADDR
              value: "atenet-router.ate-system.svc:443"
            - name: GUILD_ACTOR_JWT_ISSUER
              value: "https://idp.ate-system.svc"
            - name: GUILD_ACTOR_JWT_JWKS_URL
              value: "https://idp.ate-system.svc/openid/v1/jwks"
            - name: GUILD_ACTOR_JWT_CA_FILE
              value: "/var/run/secrets/ate/ca/ca.crt"
            - name: GUILD_ACTOR_JWT_CONTROL_AUDIENCE
              value: "guild-control"
            - name: GUILD_SUBSTRATE_SERVER_CA_FILE
              value: "/var/run/secrets/ate/ca/ca.crt"
            - name: GUILD_SUBSTRATE_CLIENT_CERT_FILE
              value: "/var/run/secrets/ate/identity/credential-bundle.pem"
            - name: GUILD_SUBSTRATE_ATESPACE
              value: "guild"
            - name: GUILD_SUBSTRATE_WORKER_POOL
              value: "guild-default"
            - name: GUILD_SUBSTRATE_WORKER_POOL_NS
              value: "guild"
          volumeMounts:
            - name: ate-ca
              mountPath: /var/run/secrets/ate/ca
              readOnly: true
            - name: ate-identity
              mountPath: /var/run/secrets/ate/identity
              readOnly: true
      volumes:
        - name: ate-ca
          projected:
            sources:
              - clusterTrustBundle:
                  signerName: servicedns.podcert.ate.dev/identity
                  labelSelector:
                    matchLabels:
                      podcert.ate.dev/canarying: live
                  path: ca.crt
        - name: ate-identity
          projected:
            sources:
              - podCertificate:
                  signerName: podidentity.podcert.ate.dev/identity
                  keyType: ECDSAP256
                  credentialBundlePath: credential-bundle.pem
```

#### `deploy/guild-gateway` (`ate-idp-server` JWKS Only)

`guild-gateway` mounts **only** the `ClusterTrustBundle` CA (no SPIFFE client SVID needed):

```yaml
spec:
  template:
    spec:
      automountServiceAccountToken: false
      containers:
        - name: guild-gateway
          env:
            - name: GUILD_ACTOR_JWT_ISSUER
              value: "https://idp.ate-system.svc"
            - name: GUILD_ACTOR_JWT_JWKS_URL
              value: "https://idp.ate-system.svc/openid/v1/jwks"
            - name: GUILD_ACTOR_JWT_CA_FILE
              value: "/var/run/secrets/ate/ca/ca.crt"
            - name: GUILD_ACTOR_JWT_AUDIENCE
              value: "guild-gateway"
          volumeMounts:
            - name: ate-ca
              mountPath: /var/run/secrets/ate/ca
              readOnly: true
      volumes:
        - name: ate-ca
          projected:
            sources:
              - clusterTrustBundle:
                  signerName: servicedns.podcert.ate.dev/identity
                  labelSelector:
                    matchLabels:
                      podcert.ate.dev/canarying: live
                  path: ca.crt
```

### 6.4 Exact `NetworkPolicy` Egress Rules (Pod `targetPort`s)

> **Critical Kubernetes Detail**: `NetworkPolicy` evaluates destination **pod `targetPort`s**, NOT Service ports. Although `atenet-router.ate-system.svc` and `idp.ate-system.svc` expose Service port `443`, their backing pods listen on **`8443`** (and `8444` for `atenet-router`). Allowing only `443` in `NetworkPolicy` will silently blackhole gRPC ingress and JWKS verification.

#### `guild-egress` (`deploy/guild` → `ate-system`)

Add the following egress rules to `NetworkPolicy/guild-egress` (alongside existing DNS, PostgreSQL `:5432`, S3 `:9000`, `guild-gateway` `:8081`, OTLP `:4318`, and IdP OIDC egress):

```yaml
# Added to NetworkPolicy/guild-egress (podSelector: app=guild)
- to:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: ate-system
      podSelector:
        matchLabels:
          app.kubernetes.io/name: ate-api-server
  ports:
    - port: 443
      protocol: TCP
- to:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: ate-system
      podSelector:
        matchLabels:
          app.kubernetes.io/name: atenet-router
  ports:
    - port: 8443
      protocol: TCP
    - port: 8444
      protocol: TCP
- to:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: ate-system
      podSelector:
        matchLabels:
          app.kubernetes.io/name: ate-idp-server
  ports:
    - port: 8443
      protocol: TCP
```

#### `guild-gateway-egress` (`deploy/guild-gateway` → `ate-system`)

Add the following egress rule to `NetworkPolicy/guild-gateway-egress` (alongside existing DNS, PostgreSQL `:5432`, external HTTPS/HTTP upstreams, and IdP OIDC egress):

```yaml
# Added to NetworkPolicy/guild-gateway-egress (podSelector: app=guild-gateway)
- to:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: ate-system
      podSelector:
        matchLabels:
          app.kubernetes.io/name: ate-idp-server
  ports:
    - port: 8443
      protocol: TCP
```

#### Summary Table of Substrate Pod `targetPort`s

| Source Pod (`ns: guild`) | Target Service (`ns: ate-system`) | Service Port | NetworkPolicy `targetPort` | Purpose |
| --- | --- | --- | --- | --- |
| `app=guild` | `api.ate-system.svc` (`ate-api-server`) | `443` | **`443`** | `substrate.ateapi.v1.Control` SPIFFE mTLS gRPC |
| `app=guild` | `atenet-router.ate-system.svc` (`atenet-router`) | `443` | **`8443`, `8444`** | `HarnessService` h2c gRPC ingress (`ate-target-actor`) |
| `app=guild` | `idp.ate-system.svc` (`ate-idp-server`) | `443` | **`8443`** | ES256 JWKS fetch for `aud: ["guild-control"]` verification |
| `app=guild-gateway` | `idp.ate-system.svc` (`ate-idp-server`) | `443` | **`8443`** | ES256 JWKS fetch for `aud: ["guild-gateway"]` verification |
| `atenet-egress` (`ate-system`) | `guild.guild.svc.cluster.local` | `8080` | **`8080`** | Internal Guild callbacks (`hosted-files`, `machine-tools`, `guild-tools`) |
| `atenet-egress` (`ate-system`) | `guild-gateway.guild.svc.cluster.local` | `8081` | **`8081`** | Hosted LLM (`/v1/*`) and Integrations MCP (`/mcp`, `/mcp/*`) |
