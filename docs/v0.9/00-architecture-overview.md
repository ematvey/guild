# Guild v0.9 — Architecture Overview

## 1. Executive Summary

Guild `v0.9` adopts a **Direct-Substrate + Guild Harness gRPC** architecture for hosted agent execution. It removes `kagent` (~18.9k LOC in `server/pkg/kagent`), `kagent-postgres`, `actor-identity-resolver`, and `AgentGateway`, replacing them with a minimal, five-component stack where `guild-server` orchestrates Agent Substrate (`ate-system` `v1.0.0`) directly and `guild-gateway` owns the credential vault, LLM proxy, and multi-connection MCP router.

This is a clean architectural cutover: there is **no migration of kagent test data, kagent Sessions, or kagent Tasks**. Existing Guild PostgreSQL data (Organizations, Members, Teams, Threads, Routines, Apps, Skills, Machines, and Gateway Integrations/LLM routes) continues seamlessly.

### Core Design Principles

1. **Direct Substrate Control**: `guild-server` talks directly to `ate-api-server` (lifecycle) and `atenet-router` (HTTP/2 h2c gRPC control plane) using SPIFFE mTLS. No intermediate orchestrator database or CRD reconciliation loop sits between a Guild Thread and its sandbox.
2. **Stateless PostgreSQL Profiles**: Agent definitions live as stateless configuration rows in Guild's PostgreSQL database (model, system instructions, harness type, tool/egress policies, and lifecycle hooks). There is **no persistent logical agent workspace** shared across Threads; every Thread and Native Subagent runs inside its own ephemeral gVisor Actor with a private `/data` volume.
3. **Hybrid Data/Control Plane Split**: High-volume LLM token streams and MCP tool payloads flow directly from the Harness inside the Actor to `guild-gateway` via `atenet-egress`, never bottlenecking `guild-server`. Control events, approvals, steering, and subagent orchestration flow directly between `guild-server` and the Harness over `atenet-router` gRPC.
4. **Zero Secrets in Sandboxes**: Actors never hold LLM API keys, OAuth tokens, shared MCP secrets, or Guild signing keys. `atenet-egress` injects short-lived ES256 `ActorJWT`s in-flight with strict audience separation (`guild-gateway` vs `guild-control`), and `guild-gateway` / `guild-server` verify them directly against `ate-idp-server` JWKS and PostgreSQL `actor_bindings`.
5. **Swappable Memory via Generic Lifecycle Hooks**: Memory is not coupled to Guild core or any Harness. External memory services (such as Hindsight) attach as ordinary configured MCP lifecycle hooks (`on_session_start`, `before_turn`, `after_turn`, `on_subagent_complete`).
6. **Preserved Product Surface**: Work Web/Desktop UI (`client/`), shared wire schemas (`protocol/`), member WebSocket live state (`pkg/hub`), Threads/Runs/Queues (`pkg/threads`), Routines (`pkg/routines`), Apps, Skills, Machines, and `guild-gateway`'s core engine remain intact.

---

## 2. The Five-Component Stack

```mermaid
flowchart LR
    subgraph Clients["Clients & Identity"]
        UI["Work Web / Desktop / Control Center"]
        ExtMCP["External MCP & A2A Clients"]
        KC["1. Keycloak (IdP)\nHuman OIDC + Workload client_credentials"]
    end

    subgraph GuildNS["Namespace: guild"]
        GS["3. Guild Server (cmd/guild-server :8080)\nThreads, Runs, Queues, Routines, Apps, Skills,\nMachines, Profiles, pkg/substrate, pkg/runtime"]
        GG["4. Guild Gateway (cmd/guild-gateway :8081)\nCredential Vault, Multi-Conn Integrations,\natomic.Pointer Cache, Hosted LLM, Audit"]
        PG[("PostgreSQL\nSingle Platform DB\n(+ actor_bindings)")]
        S3[("S3 Object Storage\nAttachments & Bundles")]
    end

    subgraph SubNS["Namespace: ate-system (2. Agent Substrate v1.0.0)"]
        API["ate-api-server (:443)\nsubstrate.ateapi.v1.Control"]
        IDP["ate-idp-server (:8443)\nES256 JWKS + ActorJWT"]
        RTR["atenet-router (:443 -> :8443)\nHTTP/2 h2c gRPC Ingress"]
        EGR["atenet-egress\nDefault-Deny + ActorJWT Injection"]
        subgraph Pool["WorkerPool: guild/guild-default (gVisor)"]
            ACT["Ephemeral Actor (thread-uuid / sub-uuid)\nGuild Harness (:80 h2c gRPC, :8081 /readyz)\n/data durable_dir (0777)"]
        end
    end

    subgraph Upstreams["External & Pluggable Services"]
        LLM["Upstream LLM Providers\n(OpenAI, Anthropic, vLLM)"]
        MCP["External MCP Servers\n(CRM, Issue Tracker, Docs)"]
        MEM["5. Swappable Memory Service\n(e.g. Hindsight via MCP Hooks)"]
    end

    UI -->|"OIDC + WebSocket ServerFrames"| GS
    ExtMCP -->|"OIDC Human or client_credentials JWT"| GG
    ExtMCP -->|"Headless Run / A2A API"| GS
    GS -->|"OIDC Discovery / JWKS"| KC
    GG -->|"OIDC JWKS (Human & Bot)"| KC

    GS <--> PG
    GG <--> PG
    GS <--> S3
    GS -->|"Internal HMAC Headers"| GG

    GS -->|"SPIFFE mTLS (Control API)"| API
    GS <-->|"SPIFFE mTLS + ate-target-actor\n(HarnessService BiDi gRPC)"| RTR
    RTR <-->|"h2c HTTP/2 :80"| ACT

    ACT -->|"Placeholder Auth"| EGR
    EGR -->|"ActorJWT aud=guild-gateway\n(/v1/* LLM + /mcp)"| GG
    EGR -->|"ActorJWT aud=guild-control\n(hosted-files, machine/guild tools)"| GS

    GG -->|"Verify ES256 JWKS"| IDP
    GS -->|"Verify ES256 JWKS"| IDP

    GG -->|"Decrypted Provider Key"| LLM
    GG -->|"Winning Conn Credential"| MCP
    GG -->|"Generic MCP Hook Calls"| MEM
    GS -.->|"Optional Direct MCP Hook"| MEM
```

### Component Responsibilities

| # | Component | Primary Ownership | Key Trust Boundaries |
| --- | --- | --- | --- |
| 1 | **Keycloak (IdP)** | Users, groups (synced to Guild Teams), and roles. Issues human OIDC JWTs and autonomous workload `client_credentials` JWTs. | Authoritative identity source for humans and external autonomous workloads; verified via JWKS by both `guild-server` and `guild-gateway`. |
| 2 | **Agent Substrate (`ate-system`, `v1.0.0`)** | Ephemeral gVisor sandboxes (`WorkerPool`), volume/memory snapshots, `ate-idp-server` ES256 `ActorJWT` minting, `atenet-router` gRPC ingress, and default-deny `atenet-egress`. | Enforces sandbox isolation, network default-deny, and cryptographic `ActorJWT` injection bound to immutable `actor_uid`. |
| 3 | **Guild Server (`cmd/guild-server`)** | Threads, Runs, Queues, Routines, Apps, Skills, Machines, **Stateless PostgreSQL Profiles**, **Substrate Runtime (`pkg/substrate` + `pkg/runtime`)**, **Thread-scoped Native Subagents**, **Generic MCP Lifecycle Hooks**, and **Headless Run / A2A-compatible API**. | Holds SPIFFE SVID to manage Actors and open `HarnessService` streams; verifies `ActorJWT` (`aud: ["guild-control"]`) on internal callbacks; pushes live `ServerFrame`s over WebSocket. |
| 4 | **Guild Gateway (`cmd/guild-gateway`)** | Semi-independent pod set owning the isolated credential vault (`GUILD_GATEWAY_MASTER_KEY_HEX`), multi-connection Integrations (strict single-winning-connection isolation, per-connection tool discovery, lock-free in-RAM `atomic.Pointer` `RuntimeSnapshot` cache), Hosted LLM Gateway (`/v1/*`), usage accounting, and tool audit logs. | Verifies Keycloak human JWTs, Keycloak `client_credentials` JWTs, Guild internal HMAC headers, and `ate-idp-server` ES256 `ActorJWT`s (`aud: ["guild-gateway"]`) directly via `actor_bindings` — zero `actor-identity-resolver`. |
| 5 | **Swappable Memory Service (e.g., Hindsight)** | External long-term memory recall and retention service invoked strictly through generic configured MCP lifecycle hooks (`on_session_start`, `before_turn`, `after_turn`, `on_subagent_complete`). | Zero memory-vendor code, SDKs, or bank schemas in Guild core or Harnesses; replaceable by any MCP-compatible hook endpoint. |

---

## 3. Hybrid Data/Control Plane Boundary

Separating the **Control Plane**, **Data Plane**, and **Internal Callback Plane** prevents `guild-server` from becoming a streaming data proxy while keeping all secrets outside the gVisor sandbox and enforcing strict audience isolation on every `ActorJWT`.

| Plane | Path | Protocol & Auth | Operations Carried |
| --- | --- | --- | --- |
| **Control Plane** | `guild-server` → `atenet-router` → Harness (`:80`) | HTTP/2 h2c gRPC (`guild.harness.v1.HarnessService` BiDi stream), SPIFFE mTLS + `ate-target-actor: guild/<actorName>` | Turn dispatch, streamed assistant deltas, thinking/reasoning events, tool approval requests & decisions, `ask_user` prompts, mid-turn steering, cancellation, native subagent spawn/join, context compaction, cursor-based stream replay. |
| **Data Plane** | Harness → `atenet-egress` → `guild-gateway` (`:8081`) | HTTP/1.1 or HTTP/2, placeholder `Authorization` replaced in-flight with ES256 `ActorJWT` (`aud: ["guild-gateway"]`, 300s TTL) | Hosted LLM inference (`/v1/models`, `/v1/chat/completions`, `/v1/responses`, `/v1/messages`) and Streamable HTTP MCP tool discovery & execution (`/mcp`, `/mcp/{slug}`). |
| **Internal Guild Callbacks** | Harness → `atenet-egress` → `guild-server` (`:8080`) | HTTP, placeholder `Authorization` replaced in-flight with ES256 `ActorJWT` (`aud: ["guild-control"]`, 300s TTL) | Hosted Thread attachments (`/api/v1/internal/hosted-files`), paired-machine project tools (`/api/v1/internal/machine-tools`), and Guild tools (`/api/v1/internal/guild-tools`: `thread_history`, `thread_search`, Apps, Skills). |

### End-to-End Turn Execution Sequence

```mermaid
sequenceDiagram
    actor Member as Member (Work UI)
    participant GS as Guild Server
    participant Hook as Memory Service (MCP Hook)
    participant Sub as Substrate (ate-api / atenet-router)
    participant Har as Harness (gVisor Actor)
    participant Egr as atenet-egress
    participant GG as Guild Gateway
    participant Up as Upstream LLM / MCP

    Member->>GS: Send turn (WebSocket / HTTP)
    GS->>Sub: Ensure Actor running (ResumeActor if suspended)
    GS->>Hook: Generic MCP hook: before_turn (optional, profile-configured)
    Hook-->>GS: Hook context injection (opaque text / metadata)

    GS->>Sub: HarnessService BiDi gRPC (ate-target-actor: guild/thread-uuid)
    Sub->>Har: Forward h2c gRPC StartTurn (prompt + hook context + cursor)

    Har->>Egr: POST http://guild-gateway:8081/v1/responses (Authorization: placeholder)
    Egr->>GG: Inject Bearer ActorJWT (ES256, aud=["guild-gateway"])
    GG->>GG: Verify ES256 JWKS + lookup actor_bindings + check route
    GG->>Up: Forward LLM request (decrypted provider API key)
    Up-->>GG: Stream tokens + tool calls
    GG-->>Har: Stream tokens + tool calls

    Har-->>GS: Stream deltas & tool request over HarnessService BiDi gRPC
    GS-->>Member: Push ServerFrame deltas over Member WebSocket

    alt External Integration Tool Call
        Har->>Egr: POST http://guild-gateway:8081/mcp (Authorization: placeholder)
        Egr->>GG: Inject Bearer ActorJWT (aud=["guild-gateway"])
        GG->>GG: Select single winning connection + enforce ceiling/RBAC
        GG->>Up: Invoke upstream MCP tool (winning credential)
        Up-->>GG: Tool result
        GG-->>Har: Tool result (+ async audit log)
    else Internal Guild Capability (Hosted Files / Machine / Guild Tools)
        Har->>Egr: POST http://guild:8080/api/v1/internal/guild-tools (Authorization: placeholder)
        Egr->>GS: Inject Bearer ActorJWT (aud=["guild-control"])
        GS->>GS: Verify ES256 JWKS + actor_bindings + Thread/Run authority
        GS-->>Har: Capability result
    end

    Har-->>GS: TurnCompleted (usage, final message, last_seq)
    GS->>Hook: Generic MCP hook: after_turn (optional, async/profile-configured)
    GS-->>Member: Push final ServerFrame (run_status=completed)
```

### Why Audience Separation Matters

A compromised process inside an Actor cannot replay an `ActorJWT` across trust domains:

- A token minted by `atenet-egress` for `guild-gateway` carries `aud: ["guild-gateway"]` and is rejected by `guild-server`'s internal callback verifier (which strictly requires `aud: ["guild-control"]`).
- Conversely, a token minted for `guild-server` carries `aud: ["guild-control"]` and is rejected by `guild-gateway`.
- Because `atenet-egress` mints and attaches the JWT on the wire outside the sandbox, the Harness process never sees the signed `ActorJWT` unless an upstream service echoes it back (which neither `guild-gateway` nor `guild-server` ever does).

---

## 4. Stateless Profiles, Native Subagents, and Generic Hooks

### Stateless PostgreSQL Profiles

In `v0.9`, an agent Profile is a pure PostgreSQL configuration record (`agent_profiles`) owned by `guild-server`:

- **Runtime selection**: Harness identifier (e.g., `codex`, `claude-code`, `pi`) mapped to a content-addressed `ActorTemplate`, plus resource sizing and optional snapshot fidelity override.
- **Model & prompting**: Gateway model alias, system prompt, compaction thresholds, and default approval policy.
- **Capability & network scope**: Allowed Guild capabilities (hosted files, machine tools, guild tools), optional profile-specific `ActorEgressPolicy` external HTTPS/TLS rules, and subagent delegation limits (max depth, max concurrency, allowed child profiles).
- **Lifecycle hooks**: Ordered list of generic MCP hook bindings (`on_session_start`, `before_turn`, `after_turn`, `on_subagent_complete`) with endpoint/integration target, tool name, timeout, and failure mode (`fail_open` vs `fail_closed`).

Because Profiles carry **no persistent logical agent workspace**, changing a Profile takes effect immediately on the next Turn or new Thread without migrating mutable workspace state or reconciling Kubernetes CRDs.

### Thread-Scoped Native Subagents

Subagents are first-class, Thread-scoped executions managed by `guild-server` (`pkg/runtime`):

1. When a parent Harness emits a `SpawnSubagent` control request on its `HarnessService` stream, `guild-server` validates the parent Profile's delegation policy and creates a dedicated ephemeral Substrate Actor (`sub-<uuid>`) bound in `actor_bindings` with both `chat_id` and `subagent_run_id`.
2. The child Actor inherits the originating caller's principal identity (human Member or autonomous Routine/workload) with optional Profile narrowing — never privilege escalation.
3. All child deltas, tool approvals, and completion states flow to `guild-server`, which persists them in PostgreSQL and pushes live `ServerFrame` updates to every ancestor Thread's WebSocket subscribers (preserving Guild's live subagent tree contract).
4. Upon completion (or parent cancellation), `guild-server` fires configured `on_subagent_complete` hooks, delivers the structured result back to the parent Harness stream, revokes the child's `actor_bindings` row, and deletes the child Actor.

### Generic MCP Lifecycle Hooks

`guild-server` invokes lifecycle hooks using standard Streamable HTTP MCP `tools/call` requests at four well-defined points:

| Hook Event | Execution Timing | Typical Use Case |
| --- | --- | --- |
| `on_session_start` | Once when a Thread starts its first Run or restores from transcript | Load user/org standing context or initialize external session state |
| `before_turn` | Before dispatching `StartTurn` to the Harness | Memory recall (e.g., Hindsight `recall`), dynamic context enrichment |
| `after_turn` | After `TurnCompleted` is committed to PostgreSQL | Memory retention (e.g., Hindsight `retain`), compliance logging, external webhooks |
| `on_subagent_complete` | After a Thread-scoped subagent finishes | Distill subagent findings into external memory or telemetry |

Guild core has **zero Hindsight-specific types, prompts, bank naming rules, or API paths**. A Hindsight deployment is configured purely as an external MCP hook target in Control Center and can be swapped for any other MCP server without code changes.

### Headless Run & A2A-Compatible API

`guild-server` exposes an HTTP API for non-interactive automation and external agent interoperability:

- **Headless Runs**: Authenticated callers (human OIDC, Guild API keys, or Keycloak `client_credentials` workloads) can create or target a Thread, submit a Turn, stream SSE progress events or poll/await completion, and retrieve structured outputs and artifacts.
- **A2A-Compatible Surface**: Thin protocol adapter over Guild's native Thread/Run/Profile engine (Agent Card discovery, task submission, streaming updates, cancellation) without requiring `kagent` or a separate task database.

---

## 5. Guild Gateway Authentication & Keycloak Autonomous Workload RBAC

`guild-gateway` (`cmd/guild-gateway`, port `8081`) remains a semi-independent pod set with its own encryption key (`GUILD_GATEWAY_MASTER_KEY_HEX`) and lock-free in-RAM `RuntimeSnapshot` (`atomic.Pointer`) refreshed periodically from PostgreSQL.

### Four Accepted Authentication Mechanisms

| Priority | Mechanism | Typical Caller | Resulting `CallerIdentity` |
| --- | --- | --- | --- |
| 1 | **Guild Internal HMAC Headers** (`X-Guild-Gateway-Key` + `X-Guild-Gateway-Sig`) | `guild-server` (Control Center admin APIs, App safe tool execution, title/judge LLM calls) | Trusted `OrgID`, `UserID`, `Role`, `Teams`, `Roles`, `IsBot` signed by `guild-server`. |
| 2 | **Substrate ES256 `ActorJWT`** (`iss: https://idp.ate-system.svc`, `aud: ["guild-gateway"]`, `sub: actor/...`) | Hosted Harnesses via `atenet-egress` | `actor_uid` extracted from `actor.ate.dev.actorUID` and resolved via active non-revoked PostgreSQL `actor_bindings` row → either human Member (`IsBot: false`) or autonomous workload (`IsBot: true`) with exact `OrgID`, `Roles`, `Teams`. |
| 3 | **Keycloak OIDC JWT** (Human OIDC or `client_credentials` workload token, verified via Keycloak JWKS) | Direct `/mcp` external clients (Cursor, Claude Code, Codex, CI/CD pipelines, autonomous bots) and Hosted `/v1/*` LLM callers | Human token (`sub` mapped to Guild Member): `IsBot: false`, synced `Teams` + token `Roles`. Service account / `client_credentials` token (no human member email/account, or `azp`/client service-account claims): `IsBot: true`, `Role: "bot"`, `Roles` extracted from `realm_access.roles` (or configured `GUILD_OIDC_ROLES_CLAIM`). |
| 4 | **Guild API Key** (`guild_...` / `gk_...`) | Headless CLI / member scripts | Resolved from hashed `api_keys` table to the owning Member or scoped bot identity. |

### Strict Single-Winning-Connection Isolation & Autonomous Workload RBAC

For every `(CallerIdentity, Integration)` pair, `guild-gateway` (`server/pkg/gateway/policy.go`) deterministically selects **at most one winning connection** and serves tools exclusively from that connection's discovered tool catalog — zero mixing and zero fallback to lower-priority tiers:

1. **Human Callers (`IsBot == false`)**:
   - **Priority #0 — Personal Member Auth**: If enabled on the integration, the caller qualifies (`audience_mode` + Keycloak roles/org/admin), and their personal OAuth/token connection is `connected`, Personal wins exclusively.
   - **Priorities #1..N — Named Shared Connections** (`Priority DESC, Name ASC`): Otherwise, the single highest-priority enabled shared connection the caller qualifies for wins.
2. **Autonomous Workloads (`IsBot == true`) — BOTH `ActorJWT` autonomous actors (Routines, headless bot runs) AND Direct `/mcp` Keycloak `client_credentials` tokens**:
   - **Personal connections are ALWAYS denied**: `EvaluateMemberAuth` unconditionally rejects `caller.IsBot == true`. Autonomous workloads never access any human's personal OAuth credentials or tokens.
   - **Shared connection qualification requires BOTH flags**:
     - `conn.Enabled == true` AND **`conn.AllowAutonomous == true`**, **AND**
     - Audience & Keycloak RBAC check:
       - `audience_mode == "roles"`: the workload's Keycloak roles (`caller.Roles` from the `client_credentials` JWT or the `actor_bindings.roles` snapshot bound to the autonomous Routine/Run) **MUST intersect `EffectiveSharedRoles`** (e.g., `mcp:crm:readonly` or custom configured roles).
       - `audience_mode == "org"`: allowed because `conn.AllowAutonomous == true` explicitly opted the connection in for autonomous org workloads.
       - `audience_mode == "admins"`: **denied** for autonomous workloads (no implicit admin override for bots).
   - **Single Winner**: Among qualifying shared connections, the single highest-priority connection (`Priority DESC, Name ASC`) wins, and its `ceiling` (`read` | `write` | `admin`) plus `tool_overrides` govern every tool call.

> **Security Invariant**: Flipping `allow_autonomous = true` on a role-gated shared connection does **not** grant every bot in the organization access to it. An autonomous Routine or `client_credentials` service account must still hold a matching Keycloak role (for example, `mcp:billing:readonly` assigned to a Keycloak service account client or bound to an authorized Routine profile).

---

## 6. Component Impact Matrix (Untouched vs Replaced vs Added)

### Preserved Untouched (Core Reuse)

| Component / Path | Role in v0.9 | Notes |
| --- | --- | --- |
| `server/pkg/threads` | Thread, Message, Run, Queue, Attachment persistence | Unchanged data model; Run execution dispatches to `pkg/runtime` instead of `pkg/kagent`. |
| `server/pkg/hub` | Member WebSocket hub, `sync` brackets, PostgreSQL `NOTIFY` fan-out | Unchanged live push architecture and ancestor subagent tree fan-out. |
| `server/pkg/routines` | Cron / trigger scheduling and Routine run tracking | Scheduling unchanged; Routine execution creates autonomous Runs on `pkg/runtime`. |
| `server/pkg/apps`, `pkg/skills`, `pkg/machines`, `pkg/projects` | Org Apps, Skills registry, paired desktop Machines, local project tools | Unchanged domain logic; internal capability handlers verify `ActorJWT` (`aud: ["guild-control"]`) directly. |
| `server/pkg/gateway` core | Multi-connection Integrations, `atomic.Pointer` `RuntimeSnapshot`, Hosted LLM proxy, Access Tester, Team Onboarding, Audit | Core preserved; extended with direct `ate-idp-server` ES256 `ActorJWT` verifier, `actor_bindings` lookup, and Keycloak autonomous role RBAC in `EvaluateSharedConnection`. |
| `protocol/` & `packages/wire` | JSON schemas, fixtures, TypeScript/Rust/Go wire contracts | Preserved; any new Harness status/compaction UI events follow standard schema-first evolution. |
| `client/` | Work Web SPA, Tauri Desktop app, Rust local engine | Preserved untouched for all Thread, Queue, Approval, Subagent tree, Apps, Skills, and Connections flows. |

### Dropped Cleanly

| Removed Component | Reason for Removal |
| --- | --- |
| `server/pkg/kagent` (~18.9k LOC) | Replaced by direct `pkg/substrate` + `pkg/runtime` (~3–4k LOC target) with full control over Harness gRPC streaming, subagents, and lifecycle hooks. |
| `kagent-postgres` | Guild PostgreSQL is once again the single database for Threads, Runs, Profiles, and `actor_bindings`. |
| `actor-identity-resolver` | Eliminated: `guild-gateway` and `guild-server` verify `ate-idp-server` ES256 `ActorJWT`s directly and look up `actor_uid` in `actor_bindings`. |
| `AgentGateway` | Eliminated: `guild-gateway` owns Hosted LLM routing, MCP tool routing, credential vaulting, and audit directly, while `atenet-egress` enforces per-Actor egress policy and JWT injection. |
| kagent / AgentGateway Helm templates (`managed-capabilities.yaml`, `kagent-ingress.yaml`, `agent-manager.yaml`) | Replaced by lean Substrate `WorkerPool`, projected SPIFFE/CA volumes, and targeted `NetworkPolicy` manifests. |

### Added / Replaced in v0.9

| New / Updated Component | Responsibility |
| --- | --- |
| `server/pkg/substrate` | `ate-api-server` `Control` gRPC client, dynamic SPIFFE mTLS loader, `ActorTemplate` content-addressing, Actor & `ActorEgressPolicy` lifecycle, shared `atenet-router` h2c gRPC transport, and reusable `ate-idp-server` ES256 JWKS verifier. |
| `server/pkg/runtime` | `guild.harness.v1.HarnessService` BiDi stream orchestrator, Stateless PostgreSQL Profiles store, `actor_bindings` persistence & revocation, Thread-scoped Native Subagent coordinator, Generic MCP Lifecycle Hook executor, and Headless Run / A2A-compatible HTTP API. |
| `controlcenter/` (Profiles, Harnesses, Hooks) | Replaces kagent `AgentTemplate` / `ModelConfig` UI with native Control Center views for Profiles, Harness images/templates, Generic MCP Lifecycle Hooks, and autonomous workload access testing. |

---

## 7. v0.9 Specification Roadmap

| Document | Scope |
| --- | --- |
| [`00-architecture-overview.md`](./00-architecture-overview.md) | System overview, 5-component stack, hybrid data/control plane, autonomous workload RBAC, impact matrix (this document). |
| [`01-substrate-integration.md`](./01-substrate-integration.md) | Verified `substrate@v1.0.0` APIs, SPIFFE mTLS, ActorTemplate/Actor/EgressPolicy lifecycle, `atenet-router` h2c gRPC, `ate-idp-server` JWKS verification, Kubernetes manifests & NetworkPolicies. |
| `02-harness-grpc-protocol.md` *(planned)* | `guild.harness.v1.HarnessService` Protobuf contract, bidirectional stream state machine, approvals, `ask_user`, steering, compaction, and cursor replay. |
| `03-profiles-hooks-subagents.md` *(planned)* | Stateless PostgreSQL Profiles schema, Generic MCP Lifecycle Hook contract, Thread-scoped Native Subagents, and Headless Run / A2A API. |
| `04-gateway-auth-and-rbac.md` *(planned)* | `guild-gateway` direct `ActorJWT` verifier, `actor_bindings` schema & cache invalidation, and Keycloak `client_credentials` autonomous RBAC enforcement. |
